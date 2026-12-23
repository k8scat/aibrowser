package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/k8scat/aibrowser/manager/internal/driver"
	"github.com/k8scat/aibrowser/manager/internal/model"
	"github.com/k8scat/aibrowser/manager/internal/store"
)

var (
	ErrInstanceLimit   = errors.New("已达到最大并发浏览器容器实例数上限")
	ErrInstanceBusy    = errors.New("浏览器容器实例正在创建或销毁中")
	ErrInstanceStopped = errors.New("浏览器容器实例未处于运行状态")
)

// CreateInstanceInput 定义新建浏览器容器实例的参数。
// 若 ProfileID 为空，则同时新建一个持久化 Profile 并挂载启动容器；
// 若传入已有 ProfileID，则将已有 Profile 重新挂载到新启动的浏览器容器上。
type CreateInstanceInput struct {
	Name               string   `json:"name"`
	ProfileID          string   `json:"profile_id"`
	ProfileName        string   `json:"profile_name"`
	ProfileDescription string   `json:"profile_description"`
	ProfileTags        []string `json:"profile_tags"`
	StartURL           string   `json:"start_url"`
	URLAllowlist       string   `json:"url_allowlist"`
	ProxyServer        string   `json:"proxy_server"`
}

// Manager 编排持久化 Profile 与浏览器容器实例的生命周期。
type Manager struct {
	store        *store.Store
	driver       driver.Driver
	maxInstances int
	logger       *slog.Logger

	mu        sync.RWMutex
	instances map[string]*model.Instance
}

func New(st *store.Store, drv driver.Driver, maxInstances int, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	if maxInstances <= 0 {
		maxInstances = 8
	}
	return &Manager{
		store:        st,
		driver:       drv,
		maxInstances: maxInstances,
		logger:       logger,
		instances:    make(map[string]*model.Instance),
	}
}

func (m *Manager) DriverName() string {
	return m.driver.Name()
}

// Reconcile 在服务启动时检查上次持久化记录的容器实例：
// 仍在运行的容器自动恢复纳管；已退出的容器清理实例记录以释放其挂载的 Profile。
func (m *Manager) Reconcile(ctx context.Context) error {
	saved := m.store.SavedInstances()
	for _, p := range saved {
		info, err := m.driver.Inspect(ctx, p.InstanceID, p.RuntimeName)
		if err != nil {
			m.logger.Warn("恢复检查浏览器容器失败", "instance_id", p.InstanceID, "error", err)
			continue
		}
		if !info.Running || info.Endpoint == "" {
			_ = m.driver.Stop(ctx, p.InstanceID, p.RuntimeName)
			_ = m.store.DeleteInstance(p.InstanceID)
			m.logger.Info("清理已退出的浏览器容器实例记录，Profile 回到空闲状态", "instance_id", p.InstanceID, "profile_id", p.ProfileID)
			continue
		}
		inst := &model.Instance{
			InstanceID:   p.InstanceID,
			Name:         p.Name,
			ProfileID:    p.ProfileID,
			Status:       model.StatusRunning,
			StartURL:     p.StartURL,
			URLAllowlist: p.URLAllowlist,
			ProxyServer:  p.ProxyServer,
			RuntimeName:  info.RuntimeName,
			CreatedAt:    p.CreatedAt,
			Endpoint:     info.Endpoint,
			BrowserToken: p.BrowserToken,
			HandoffToken: p.HandoffToken,
		}
		m.mu.Lock()
		m.instances[inst.InstanceID] = inst
		m.mu.Unlock()
		m.logger.Info("已恢复纳管运行中的浏览器容器实例", "instance_id", inst.InstanceID, "profile_id", inst.ProfileID, "runtime", info.RuntimeName)
	}
	return nil
}

func (m *Manager) activeMapLocked() map[string]string {
	out := make(map[string]string, len(m.instances))
	for id, inst := range m.instances {
		out[inst.ProfileID] = id
	}
	return out
}

func (m *Manager) activeMap() map[string]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.activeMapLocked()
}

// ListProfiles 返回全部持久化 Profile 及其当前挂载状态。
func (m *Manager) ListProfiles() []model.Profile {
	return m.store.ListProfiles(m.activeMap())
}

// GetProfile 返回单个 Profile。
func (m *Manager) GetProfile(profileID string) (model.Profile, error) {
	if !store.ValidID(profileID) {
		return model.Profile{}, store.ErrNotFound
	}
	p, ok := m.store.GetProfile(profileID, m.activeMap())
	if !ok {
		return model.Profile{}, store.ErrNotFound
	}
	return p, nil
}

// CreateProfile 创建一个尚未启动容器的空持久化 Profile。
func (m *Manager) CreateProfile(name, description string, tags []string) (model.Profile, error) {
	return m.store.CreateProfile(name, description, tags)
}

// UpdateProfile 更新 Profile 的名称、描述或标签。
func (m *Manager) UpdateProfile(profileID string, name, description *string, tags *[]string) (model.Profile, error) {
	if !store.ValidID(profileID) {
		return model.Profile{}, store.ErrNotFound
	}
	p, err := m.store.UpdateProfile(profileID, name, description, tags)
	if err != nil {
		return model.Profile{}, err
	}
	p.ActiveInstanceID = m.activeMap()[profileID]
	return p, nil
}

// DeleteProfile 彻底删除空闲 Profile 及其磁盘数据（若正被容器挂载则拒绝）。
func (m *Manager) DeleteProfile(profileID string) error {
	if !store.ValidID(profileID) {
		return store.ErrNotFound
	}
	return m.store.DeleteProfile(profileID, m.activeMap())
}

// ListInstances 实时刷新状态并返回当前全部浏览器容器实例。
func (m *Manager) ListInstances(ctx context.Context) []model.Instance {
	m.mu.RLock()
	snapshot := make([]*model.Instance, 0, len(m.instances))
	for _, inst := range m.instances {
		cpy := *inst
		snapshot = append(snapshot, &cpy)
	}
	m.mu.RUnlock()

	active := m.activeMap()
	profiles := map[string]string{}
	for _, p := range m.store.ListProfiles(active) {
		profiles[p.ProfileID] = p.Name
	}

	out := make([]model.Instance, 0, len(snapshot))
	for _, inst := range snapshot {
		if inst.Status == model.StatusRunning && inst.RuntimeName != "" {
			if info, err := m.driver.Inspect(ctx, inst.InstanceID, inst.RuntimeName); err == nil {
				if !info.Running {
					inst.Status = model.StatusFailed
					inst.LastError = info.Message
				} else if info.Endpoint != "" {
					inst.Endpoint = info.Endpoint
				}
			}
		}
		out = append(out, decorateInstance(*inst, profiles[inst.ProfileID]))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// GetInstance 查询单个浏览器容器实例详情。
func (m *Manager) GetInstance(ctx context.Context, instanceID string) (model.Instance, error) {
	inst, err := m.lookupInstance(ctx, instanceID)
	if err != nil {
		return model.Instance{}, err
	}
	p, _ := m.store.GetProfile(inst.ProfileID, m.activeMap())
	return decorateInstance(inst, p.Name), nil
}

// LookupRunningByProfile 查找指定持久化 Profile 当前挂载的运行中容器实例。
func (m *Manager) LookupRunningByProfile(ctx context.Context, profileID string) (model.Instance, error) {
	if !store.ValidID(profileID) {
		return model.Instance{}, store.ErrNotFound
	}
	if _, ok := m.store.GetProfile(profileID, nil); !ok {
		return model.Instance{}, store.ErrNotFound
	}
	m.mu.RLock()
	var instanceID string
	for id, inst := range m.instances {
		if inst.ProfileID == profileID {
			instanceID = id
			break
		}
	}
	m.mu.RUnlock()
	if instanceID == "" {
		return model.Instance{}, ErrInstanceStopped
	}
	return m.LookupRunningTarget(ctx, instanceID)
}

// LookupRunningTarget 供反向代理使用，返回运行中容器实例的内部 Endpoint 与访问令牌。
func (m *Manager) LookupRunningTarget(ctx context.Context, instanceID string) (model.Instance, error) {
	inst, err := m.lookupInstance(ctx, instanceID)
	if err != nil {
		return model.Instance{}, err
	}
	if inst.Status != model.StatusRunning || inst.Endpoint == "" {
		return model.Instance{}, ErrInstanceStopped
	}
	return inst, nil
}

func (m *Manager) lookupInstance(ctx context.Context, instanceID string) (model.Instance, error) {
	if !store.ValidID(instanceID) {
		return model.Instance{}, store.ErrNotFound
	}
	m.mu.RLock()
	ptr := m.instances[instanceID]
	if ptr == nil {
		m.mu.RUnlock()
		return model.Instance{}, store.ErrNotFound
	}
	inst := *ptr
	m.mu.RUnlock()

	if inst.Status == model.StatusRunning && inst.RuntimeName != "" {
		if info, err := m.driver.Inspect(ctx, inst.InstanceID, inst.RuntimeName); err == nil {
			m.mu.Lock()
			if cur := m.instances[instanceID]; cur != nil {
				if !info.Running {
					cur.Status = model.StatusFailed
					cur.LastError = info.Message
				} else if info.Endpoint != "" {
					cur.Endpoint = info.Endpoint
				}
				inst = *cur
			}
			m.mu.Unlock()
		}
	}
	return inst, nil
}

// CreateInstance 真实拉起一个新的浏览器容器，挂载新建或指定的持久化 Profile。
func (m *Manager) CreateInstance(ctx context.Context, in CreateInstanceInput) (model.Instance, error) {
	startURL := strings.TrimSpace(in.StartURL)
	if startURL != "" && startURL != "about:blank" {
		u, err := url.Parse(startURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return model.Instance{}, fmt.Errorf("%w: start_url 必须是合法的 http/https 地址", store.ErrInvalidInput)
		}
	}

	profileID := strings.TrimSpace(in.ProfileID)
	var prof model.Profile
	var createdNewProfile bool
	if profileID == "" {
		pName := strings.TrimSpace(in.ProfileName)
		if pName == "" {
			pName = strings.TrimSpace(in.Name)
		}
		if pName == "" {
			pName = "Browser Profile " + time.Now().UTC().Format("20060102-150405")
		}
		var err error
		prof, err = m.store.CreateProfile(pName, in.ProfileDescription, in.ProfileTags)
		if err != nil {
			return model.Instance{}, err
		}
		profileID = prof.ProfileID
		createdNewProfile = true
	} else {
		if !store.ValidID(profileID) {
			return model.Instance{}, fmt.Errorf("%w: profile_id 无效", store.ErrInvalidInput)
		}
		var ok bool
		prof, ok = m.store.GetProfile(profileID, nil)
		if !ok {
			return model.Instance{}, store.ErrNotFound
		}
	}

	instName := strings.TrimSpace(in.Name)
	if instName == "" {
		instName = prof.Name
	}
	if len([]rune(instName)) > 80 {
		if createdNewProfile {
			_ = m.store.DeleteProfile(profileID, nil)
		}
		return model.Instance{}, fmt.Errorf("%w: 实例名称不超过 80 个字符", store.ErrInvalidInput)
	}

	instID := store.NewID("brw")
	browserToken := store.NewToken("abt")
	handoffToken := store.NewToken("hnd")
	now := time.Now().UTC()

	placeholder := &model.Instance{
		InstanceID:   instID,
		Name:         instName,
		ProfileID:    profileID,
		ProfileName:  prof.Name,
		Status:       model.StatusStarting,
		StartURL:     startURL,
		URLAllowlist: strings.TrimSpace(in.URLAllowlist),
		ProxyServer:  strings.TrimSpace(in.ProxyServer),
		CreatedAt:    now,
		BrowserToken: browserToken,
		HandoffToken: handoffToken,
	}

	// 原子抢占并发配额与 Profile 单写锁（同一时刻一个 Profile 只能被一个浏览器容器挂载）
	m.mu.Lock()
	if len(m.instances) >= m.maxInstances {
		m.mu.Unlock()
		if createdNewProfile {
			_ = m.store.DeleteProfile(profileID, nil)
		}
		return model.Instance{}, ErrInstanceLimit
	}
	for _, existing := range m.instances {
		if existing.ProfileID == profileID {
			m.mu.Unlock()
			return model.Instance{}, store.ErrProfileInUse
		}
	}
	m.instances[instID] = placeholder
	m.mu.Unlock()

	if err := m.store.TouchProfileUsed(profileID); err != nil {
		m.mu.Lock()
		delete(m.instances, instID)
		m.mu.Unlock()
		return model.Instance{}, err
	}

	info, err := m.driver.Start(ctx, driver.StartRequest{
		InstanceID:     instID,
		ProfileID:      profileID,
		ProfileSubpath: m.store.ProfileSubpath(profileID),
		BrowserToken:   browserToken,
		StartURL:       placeholder.StartURL,
		URLAllowlist:   placeholder.URLAllowlist,
		ProxyServer:    placeholder.ProxyServer,
	})
	if err != nil {
		m.mu.Lock()
		delete(m.instances, instID)
		m.mu.Unlock()
		return model.Instance{}, err
	}

	persisted := model.PersistedInstance{
		InstanceID:   instID,
		Name:         instName,
		ProfileID:    profileID,
		Status:       model.StatusRunning,
		StartURL:     placeholder.StartURL,
		URLAllowlist: placeholder.URLAllowlist,
		ProxyServer:  placeholder.ProxyServer,
		RuntimeName:  info.RuntimeName,
		BrowserToken: browserToken,
		HandoffToken: handoffToken,
		CreatedAt:    now,
	}
	if err := m.store.SaveInstance(persisted); err != nil {
		_ = m.driver.Stop(context.Background(), instID, info.RuntimeName)
		m.mu.Lock()
		delete(m.instances, instID)
		m.mu.Unlock()
		return model.Instance{}, err
	}

	m.mu.Lock()
	placeholder.Status = model.StatusRunning
	placeholder.RuntimeName = info.RuntimeName
	placeholder.Endpoint = info.Endpoint
	result := decorateInstance(*placeholder, prof.Name)
	m.mu.Unlock()

	m.logger.Info("已启动浏览器容器实例", "instance_id", instID, "profile_id", profileID, "runtime", info.RuntimeName)
	return result, nil
}

// DeleteInstance 销毁浏览器容器实例，但完整保留所挂载的 Profile 数据目录。
func (m *Manager) DeleteInstance(ctx context.Context, instanceID string) error {
	if !store.ValidID(instanceID) {
		return store.ErrNotFound
	}
	m.mu.RLock()
	ptr := m.instances[instanceID]
	if ptr == nil {
		m.mu.RUnlock()
		return store.ErrNotFound
	}
	if ptr.Status == model.StatusStarting {
		m.mu.RUnlock()
		return ErrInstanceBusy
	}
	runtimeName := ptr.RuntimeName
	profileID := ptr.ProfileID
	m.mu.RUnlock()

	if err := m.driver.Stop(ctx, instanceID, runtimeName); err != nil {
		return err
	}
	_ = m.store.DeleteInstance(instanceID)

	m.mu.Lock()
	delete(m.instances, instanceID)
	m.mu.Unlock()

	m.logger.Info("已销毁浏览器容器实例并保留持久化 Profile", "instance_id", instanceID, "profile_id", profileID, "runtime", runtimeName)
	return nil
}

func decorateInstance(inst model.Instance, profileName string) model.Instance {
	inst.ProfileName = profileName
	if inst.Status == model.StatusRunning {
		inst.CDPPath = "/v1/instances/" + inst.InstanceID + "/cdp"
		if inst.HandoffToken != "" {
			inst.HandoffURL = "/v1/instances/" + inst.InstanceID + "/handoff/" + inst.HandoffToken
		}
	}
	return inst
}

package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/k8scat/aibrowser/manager/internal/model"
)

var validID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,63}$`)

var (
	ErrNotFound      = errors.New("资源不存在")
	ErrProfileInUse  = errors.New("该 Profile 当前已挂载在运行中的浏览器容器上，请先删除容器实例")
	ErrInvalidInput  = errors.New("参数不合法")
)

type stateFile struct {
	Version   int                       `json:"version"`
	Profiles  []model.Profile           `json:"profiles"`
	Instances []model.PersistedInstance `json:"instances"`
}

// Store 负责在 DataDir 下持久化 Profile 目录和元数据状态。
type Store struct {
	dataDir string
	logger  *slog.Logger

	mu        sync.Mutex
	profiles  map[string]model.Profile
	instances map[string]model.PersistedInstance
}

// Open 初始化持久化目录、加载状态并在启用时自动纳管历史遗留的 Chromium Profile 目录。
func Open(dataDir string, adoptLegacy bool, logger *slog.Logger) (*Store, error) {
	if logger == nil {
		logger = slog.Default()
	}
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	profilesRoot := filepath.Join(absDir, "profiles")
	metaRoot := filepath.Join(absDir, "manager")
	if err := os.MkdirAll(profilesRoot, 0o755); err != nil {
		return nil, fmt.Errorf("创建 profiles 目录失败: %w", err)
	}
	if err := os.MkdirAll(metaRoot, 0o700); err != nil {
		return nil, fmt.Errorf("创建 manager 目录失败: %w", err)
	}
	s := &Store{
		dataDir:   absDir,
		logger:    logger,
		profiles:  make(map[string]model.Profile),
		instances: make(map[string]model.PersistedInstance),
	}
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	if adoptLegacy {
		if adopted, err := s.adoptLegacyProfilesLocked(); err != nil {
			logger.Warn("扫描历史 Profile 目录时出现非致命错误", "error", err)
		} else if adopted > 0 {
			if err := s.saveLocked(); err != nil {
				return nil, err
			}
		}
	}
	return s, nil
}

func (s *Store) statePath() string {
	return filepath.Join(s.dataDir, "manager", "state.json")
}

// ProfileHostSubpath 返回某个 Profile 相对于 DataDir 的子目录路径（例如 profiles/prof_xxx）。
func (s *Store) ProfileSubpath(profileID string) string {
	return filepath.ToSlash(filepath.Join("profiles", profileID))
}

// ProfileDir 返回某个 Profile 在当前进程文件系统中的绝对路径（内含 profile/ 与 downloads/）。
func (s *Store) ProfileDir(profileID string) string {
	return filepath.Join(s.dataDir, "profiles", profileID)
}

func (s *Store) loadLocked() error {
	raw, err := os.ReadFile(s.statePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取状态文件失败: %w", err)
	}
	var st stateFile
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("解析状态文件失败: %w", err)
	}
	for _, p := range st.Profiles {
		if validID.MatchString(p.ProfileID) {
			p.ActiveInstanceID = ""
			s.profiles[p.ProfileID] = p
		}
	}
	for _, inst := range st.Instances {
		if validID.MatchString(inst.InstanceID) && validID.MatchString(inst.ProfileID) {
			s.instances[inst.InstanceID] = inst
		}
	}
	return nil
}

func (s *Store) saveLocked() error {
	profiles := make([]model.Profile, 0, len(s.profiles))
	for _, p := range s.profiles {
		copyP := p
		copyP.ActiveInstanceID = ""
		profiles = append(profiles, copyP)
	}
	sort.Slice(profiles, func(i, j int) bool {
		return profiles[i].CreatedAt.Before(profiles[j].CreatedAt)
	})
	instances := make([]model.PersistedInstance, 0, len(s.instances))
	for _, inst := range s.instances {
		instances = append(instances, inst)
	}
	sort.Slice(instances, func(i, j int) bool {
		return instances[i].CreatedAt.Before(instances[j].CreatedAt)
	})

	payload, err := json.MarshalIndent(stateFile{
		Version:   1,
		Profiles:  profiles,
		Instances: instances,
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.statePath() + ".tmp"
	if err := os.WriteFile(tmp, append(payload, '\n'), 0o600); err != nil {
		return fmt.Errorf("写入临时状态文件失败: %w", err)
	}
	return os.Rename(tmp, s.statePath())
}

// adoptLegacyProfilesLocked 检查 DataDir 根目录下是否有单容器时代的遗留 Chromium profile（如 /data/profile），
// 若当前尚未纳管任何 Profile，则无损拷贝纳管为一个标准 Profile，确保升级后保留原有登录态。
func (s *Store) adoptLegacyProfilesLocked() (int, error) {
	if len(s.profiles) > 0 {
		return 0, nil
	}
	candidates := []struct {
		dir  string
		name string
		desc string
	}{
		{dir: filepath.Join(s.dataDir, "profile"), name: "默认迁移 Profile", desc: "升级前已持久化的浏览器登录数据"},
	}
	entries, _ := os.ReadDir(s.dataDir)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		n := entry.Name()
		if n == "profile" || n == "downloads" || n == "profiles" || n == "manager" || n == "lost+found" || n == "snapshots" {
			continue
		}
		candidates = append(candidates, struct {
			dir  string
			name string
			desc string
		}{
			dir:  filepath.Join(s.dataDir, n),
			name: "迁移 Profile (" + n + ")",
			desc: "从历史目录 " + n + " 自动纳管的持久化数据",
		})
	}

	adopted := 0
	for _, c := range candidates {
		if !looksLikeChromiumProfile(c.dir) {
			continue
		}
		id := NewID("prof")
		dstRoot := s.ProfileDir(id)
		dstProfile := filepath.Join(dstRoot, "profile")
		dstDownloads := filepath.Join(dstRoot, "downloads")
		if err := os.MkdirAll(dstProfile, 0o755); err != nil {
			return adopted, err
		}
		if err := os.MkdirAll(dstDownloads, 0o755); err != nil {
			return adopted, err
		}
		if err := copyDirFiltered(c.dir, dstProfile); err != nil {
			s.logger.Warn("复制历史 Profile 失败，跳过", "src", c.dir, "error", err)
			_ = os.RemoveAll(dstRoot)
			continue
		}
		cleanSingletonLocks(dstProfile)
		now := time.Now().UTC()
		s.profiles[id] = model.Profile{
			ProfileID:   id,
			Name:        c.name,
			Description: c.desc,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		s.logger.Info("adopted existing chromium profile directory", "profile_id", id, "source", c.dir)
		adopted++
		if filepath.Base(c.dir) == "profile" {
			break
		}
	}
	return adopted, nil
}

func looksLikeChromiumProfile(dir string) bool {
	if st, err := os.Stat(filepath.Join(dir, "Default")); err == nil && st.IsDir() {
		return true
	}
	if st, err := os.Stat(filepath.Join(dir, "Local State")); err == nil && !st.IsDir() {
		return true
	}
	return false
}

// CreateProfile 创建一个全新的持久化 Profile 目录。
func (s *Store) CreateProfile(name, description string, tags []string) (model.Profile, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 80 {
		return model.Profile{}, fmt.Errorf("%w: Profile 名称必填且不超过 80 个字符", ErrInvalidInput)
	}
	description = strings.TrimSpace(description)
	if len([]rune(description)) > 300 {
		return model.Profile{}, fmt.Errorf("%w: 备注不超过 300 个字符", ErrInvalidInput)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	id := NewID("prof")
	root := s.ProfileDir(id)
	if err := os.MkdirAll(filepath.Join(root, "profile"), 0o755); err != nil {
		return model.Profile{}, err
	}
	if err := os.MkdirAll(filepath.Join(root, "downloads"), 0o755); err != nil {
		return model.Profile{}, err
	}
	now := time.Now().UTC()
	p := model.Profile{
		ProfileID:   id,
		Name:        name,
		Description: description,
		Tags:        cleanTags(tags),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	s.profiles[id] = p
	if err := s.saveLocked(); err != nil {
		delete(s.profiles, id)
		_ = os.RemoveAll(root)
		return model.Profile{}, err
	}
	return p, nil
}

// UpdateProfile 修改 Profile 的名称、描述或标签。
func (s *Store) UpdateProfile(profileID string, name, description *string, tags *[]string) (model.Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.profiles[profileID]
	if !ok {
		return model.Profile{}, ErrNotFound
	}
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" || len([]rune(trimmed)) > 80 {
			return model.Profile{}, fmt.Errorf("%w: Profile 名称必填且不超过 80 个字符", ErrInvalidInput)
		}
		p.Name = trimmed
	}
	if description != nil {
		trimmed := strings.TrimSpace(*description)
		if len([]rune(trimmed)) > 300 {
			return model.Profile{}, fmt.Errorf("%w: 备注不超过 300 个字符", ErrInvalidInput)
		}
		p.Description = trimmed
	}
	if tags != nil {
		p.Tags = cleanTags(*tags)
	}
	p.UpdatedAt = time.Now().UTC()
	s.profiles[profileID] = p
	if err := s.saveLocked(); err != nil {
		return model.Profile{}, err
	}
	return p, nil
}

// TouchProfileUsed 更新 Profile 最近挂载使用时间并清理过期残留锁。
func (s *Store) TouchProfileUsed(profileID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.profiles[profileID]
	if !ok {
		return ErrNotFound
	}
	root := s.ProfileDir(profileID)
	if err := os.MkdirAll(filepath.Join(root, "profile"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, "downloads"), 0o755); err != nil {
		return err
	}
	cleanSingletonLocks(filepath.Join(root, "profile"))
	now := time.Now().UTC()
	p.LastUsedAt = &now
	p.UpdatedAt = now
	s.profiles[profileID] = p
	return s.saveLocked()
}

// DeleteProfile 彻底删除未被挂载的 Profile 元数据及其持久化磁盘目录。
func (s *Store) DeleteProfile(profileID string, activeByProfile map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.profiles[profileID]; !ok {
		return ErrNotFound
	}
	if instID := activeByProfile[profileID]; instID != "" {
		return ErrProfileInUse
	}
	for _, inst := range s.instances {
		if inst.ProfileID == profileID {
			return ErrProfileInUse
		}
	}
	delete(s.profiles, profileID)
	if err := s.saveLocked(); err != nil {
		return err
	}
	return os.RemoveAll(s.ProfileDir(profileID))
}

// GetProfile 返回单个 Profile 快照。
func (s *Store) GetProfile(profileID string, activeByProfile map[string]string) (model.Profile, bool) {
	s.mu.Lock()
	p, ok := s.profiles[profileID]
	s.mu.Unlock()
	if !ok {
		return model.Profile{}, false
	}
	p.ActiveInstanceID = activeByProfile[p.ProfileID]
	p.SizeBytes = dirSizeBytes(s.ProfileDir(p.ProfileID))
	return p, true
}

// ListProfiles 按创建时间倒序返回全部 Profile。
func (s *Store) ListProfiles(activeByProfile map[string]string) []model.Profile {
	s.mu.Lock()
	list := make([]model.Profile, 0, len(s.profiles))
	for _, p := range s.profiles {
		list = append(list, p)
	}
	s.mu.Unlock()

	for i := range list {
		list[i].ActiveInstanceID = activeByProfile[list[i].ProfileID]
		list[i].SizeBytes = dirSizeBytes(s.ProfileDir(list[i].ProfileID))
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].CreatedAt.After(list[j].CreatedAt)
	})
	return list
}

// SaveInstance 持久化运行中容器实例的记录。
func (s *Store) SaveInstance(inst model.PersistedInstance) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.instances[inst.InstanceID] = inst
	return s.saveLocked()
}

// DeleteInstance 移除容器实例记录（保留 Profile 数据）。
func (s *Store) DeleteInstance(instanceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.instances, instanceID)
	return s.saveLocked()
}

// SavedInstances 返回上次保存的全部实例记录。
func (s *Store) SavedInstances() []model.PersistedInstance {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]model.PersistedInstance, 0, len(s.instances))
	for _, v := range s.instances {
		out = append(out, v)
	}
	return out
}

// NewID 生成带前缀的随机安全 ID（仅小写字母、数字和下划线）。
func NewID(prefix string) string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(raw[:])
}

// NewToken 生成 32 位随机访问令牌，满足 aibrowser >=24 位校验且兼容默认 nginx map_hash_bucket_size。
func NewToken(prefix string) string {
	var raw [14]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s_%d_tok", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(raw[:])
}

// ValidID 判断资源 ID 格式是否合法。
func ValidID(id string) bool {
	return validID.MatchString(id)
}

func cleanTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, t := range tags {
		v := strings.TrimSpace(t)
		if v == "" || len([]rune(v)) > 32 || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
		if len(out) >= 10 {
			break
		}
	}
	return out
}

func cleanSingletonLocks(profileDir string) {
	for _, name := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
		_ = os.Remove(filepath.Join(profileDir, name))
	}
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func copyDirFiltered(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		base := filepath.Base(rel)
		// 跳过 Chromium 单实例符号链接锁和临时 socket
		if base == "SingletonLock" || base == "SingletonSocket" || base == "SingletonCookie" || base == "RunningChromeVersion" {
			return nil
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
}

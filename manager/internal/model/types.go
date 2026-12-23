package model

import "time"

// Profile 表示一个独立的持久化 Chromium 用户数据目录。
// 删除浏览器容器实例不会删除 Profile，Profile 可随时重新挂载到新容器实例。
type Profile struct {
	ProfileID        string     `json:"profile_id"`
	Name             string     `json:"name"`
	Description      string     `json:"description"`
	Tags             []string   `json:"tags,omitempty"`
	ActiveInstanceID string     `json:"active_instance_id,omitempty"`
	SizeBytes        int64      `json:"size_bytes"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	LastUsedAt       *time.Time `json:"last_used_at,omitempty"`
}

// InstanceStatus 表示浏览器容器实例的状态。
type InstanceStatus string

const (
	StatusStarting InstanceStatus = "starting"
	StatusRunning  InstanceStatus = "running"
	StatusFailed   InstanceStatus = "failed"
)

// Instance 表示一个真实运行的 aibrowser 容器实例（Docker 容器或 K8s Pod）。
type Instance struct {
	InstanceID   string         `json:"instance_id"`
	Name         string         `json:"name"`
	ProfileID    string         `json:"profile_id"`
	ProfileName  string         `json:"profile_name"`
	Status       InstanceStatus `json:"status"`
	StartURL     string         `json:"start_url,omitempty"`
	URLAllowlist string         `json:"url_allowlist,omitempty"`
	ProxyServer  string         `json:"proxy_server,omitempty"`
	RuntimeName  string         `json:"runtime_name,omitempty"`
	LastError    string         `json:"last_error,omitempty"`
	HandoffURL   string         `json:"handoff_url,omitempty"`
	CDPPath      string         `json:"cdp_path,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`

	// 内部字段：不对外序列化，防止泄露容器访问令牌或内部地址
	Endpoint     string `json:"-"`
	BrowserToken string `json:"-"`
	HandoffToken string `json:"-"`
}

// PersistedInstance 是写入磁盘的容器实例元数据，用于在 manager 重启后无损恢复纳管正在运行的浏览器容器。
type PersistedInstance struct {
	InstanceID   string         `json:"instance_id"`
	Name         string         `json:"name"`
	ProfileID    string         `json:"profile_id"`
	Status       InstanceStatus `json:"status"`
	StartURL     string         `json:"start_url,omitempty"`
	URLAllowlist string         `json:"url_allowlist,omitempty"`
	ProxyServer  string         `json:"proxy_server,omitempty"`
	RuntimeName  string         `json:"runtime_name,omitempty"`
	BrowserToken string         `json:"browser_token"`
	HandoffToken string         `json:"handoff_token"`
	CreatedAt    time.Time      `json:"created_at"`
}

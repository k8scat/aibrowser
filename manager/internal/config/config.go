package config

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

var dnsLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// Config 保存 aibrowser-manager 的全部运行配置。
type Config struct {
	ListenAddr    string
	APIToken      string
	Driver        string // "docker" 或 "kubernetes"
	DataDir       string // Profile 持久化根目录（容器内视角，如 /data）
	BrowserImage  string
	ShmSize       string
	MaxInstances  int
	AdoptLegacy   bool

	// Docker 驱动专属配置
	HostDataDir   string // Docker 宿主机上的对应挂载路径（默认等于 DataDir）
	DockerNetwork string // Docker 网络（默认 bridge，若 manager 在容器内可设为同一网络）
	DockerUseHostPort bool // 若为 true，通过 127.0.0.1 随机宿主机端口访问容器（适合 manager 跑在宿主机）

	// Kubernetes 驱动专属配置
	K8sNamespace       string
	K8sPodName         string
	K8sNodeName        string
	K8sPVCName         string
	K8sImagePullSecret string
	K8sRequestCPU      string
	K8sRequestMemory   string
	K8sLimitCPU        string
	K8sLimitMemory     string
	K8sPodLabels       map[string]string
}

// LoadFromEnv 从环境变量加载并校验配置。
func LoadFromEnv() (Config, error) {
	return Load(os.Getenv)
}

// Load 从给定的环境变量读取函数解析配置。
func Load(getenv func(string) string) (Config, error) {
	get := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}

	c := Config{
		ListenAddr:         get("AIBROWSER_MANAGER_LISTEN_ADDR", ":8090"),
		APIToken:           strings.TrimSpace(getenv("AIBROWSER_MANAGER_API_TOKEN")),
		Driver:             strings.ToLower(get("AIBROWSER_MANAGER_DRIVER", "docker")),
		DataDir:            get("AIBROWSER_MANAGER_DATA_DIR", "/data"),
		BrowserImage:       get("AIBROWSER_MANAGER_BROWSER_IMAGE", "ghcr.io/k8scat/aibrowser:v0.3.0"),
		ShmSize:            get("AIBROWSER_MANAGER_SHM_SIZE", "1Gi"),
		MaxInstances:       8,
		AdoptLegacy:        get("AIBROWSER_MANAGER_ADOPT_LEGACY", "true") == "true",
		HostDataDir:        strings.TrimSpace(getenv("AIBROWSER_MANAGER_HOST_DATA_DIR")),
		DockerNetwork:      strings.TrimSpace(getenv("AIBROWSER_MANAGER_DOCKER_NETWORK")),
		DockerUseHostPort:  get("AIBROWSER_MANAGER_DOCKER_HOST_PORT", "true") == "true",
		K8sNamespace:       strings.TrimSpace(getenv("AIBROWSER_MANAGER_K8S_NAMESPACE")),
		K8sPodName:         strings.TrimSpace(getenv("AIBROWSER_MANAGER_K8S_POD_NAME")),
		K8sNodeName:        strings.TrimSpace(getenv("AIBROWSER_MANAGER_K8S_NODE_NAME")),
		K8sPVCName:         strings.TrimSpace(getenv("AIBROWSER_MANAGER_K8S_PVC_NAME")),
		K8sImagePullSecret: strings.TrimSpace(getenv("AIBROWSER_MANAGER_K8S_IMAGE_PULL_SECRET")),
		K8sRequestCPU:      get("AIBROWSER_MANAGER_K8S_REQUEST_CPU", "100m"),
		K8sRequestMemory:   get("AIBROWSER_MANAGER_K8S_REQUEST_MEMORY", "256Mi"),
		K8sLimitCPU:        get("AIBROWSER_MANAGER_K8S_LIMIT_CPU", "1500m"),
		K8sLimitMemory:     get("AIBROWSER_MANAGER_K8S_LIMIT_MEMORY", "2Gi"),
		K8sPodLabels:       map[string]string{},
	}

	if rawMax := strings.TrimSpace(getenv("AIBROWSER_MANAGER_MAX_INSTANCES")); rawMax != "" {
		n, err := strconv.Atoi(rawMax)
		if err != nil || n < 1 || n > 64 {
			return Config{}, fmt.Errorf("AIBROWSER_MANAGER_MAX_INSTANCES 必须在 1..64 之间")
		}
		c.MaxInstances = n
	}

	if c.HostDataDir == "" {
		c.HostDataDir = c.DataDir
	}

	if rawLabels := strings.TrimSpace(getenv("AIBROWSER_MANAGER_K8S_POD_LABELS")); rawLabels != "" {
		for _, pair := range strings.Split(rawLabels, ",") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			kv := strings.SplitN(pair, "=", 2)
			if len(kv) != 2 || strings.TrimSpace(kv[0]) == "" || strings.TrimSpace(kv[1]) == "" {
				return Config{}, fmt.Errorf("AIBROWSER_MANAGER_K8S_POD_LABELS 格式无效: %q", pair)
			}
			c.K8sPodLabels[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
		}
	}

	switch c.Driver {
	case "docker":
	case "kubernetes", "k8s":
		c.Driver = "kubernetes"
		if c.K8sNamespace == "" {
			if data, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
				c.K8sNamespace = strings.TrimSpace(string(data))
			}
		}
		if c.K8sNamespace == "" || !dnsLabel.MatchString(c.K8sNamespace) {
			return Config{}, fmt.Errorf("kubernetes 驱动需要合法的 AIBROWSER_MANAGER_K8S_NAMESPACE")
		}
		if c.K8sPVCName == "" || !dnsLabel.MatchString(c.K8sPVCName) {
			return Config{}, fmt.Errorf("kubernetes 驱动需要合法的 AIBROWSER_MANAGER_K8S_PVC_NAME")
		}
	default:
		return Config{}, fmt.Errorf("不支持的驱动类型 %q（支持 docker 或 kubernetes）", c.Driver)
	}

	if c.DataDir == "" {
		return Config{}, fmt.Errorf("AIBROWSER_MANAGER_DATA_DIR 不能为空")
	}
	if c.BrowserImage == "" {
		return Config{}, fmt.Errorf("AIBROWSER_MANAGER_BROWSER_IMAGE 不能为空")
	}
	return c, nil
}

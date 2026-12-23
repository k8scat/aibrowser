package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/k8scat/aibrowser/manager/internal/config"
)

// DockerDriver 通过宿主机 docker CLI 创建、查询和销毁真实的 aibrowser 容器。
type DockerDriver struct {
	image       string
	hostDataDir string
	shmSize     string
	network     string
	useHostPort bool
	httpClient  *http.Client
}

func NewDockerDriver(cfg config.Config) *DockerDriver {
	shm := strings.ToLower(strings.TrimSpace(cfg.ShmSize))
	shm = strings.TrimSuffix(shm, "i") // 兼容 K8s 的 1Gi 写法转为 docker 的 1g
	if shm == "" {
		shm = "1g"
	}
	return &DockerDriver{
		image:       cfg.BrowserImage,
		hostDataDir: cfg.HostDataDir,
		shmSize:     shm,
		network:     cfg.DockerNetwork,
		useHostPort: cfg.DockerUseHostPort,
		httpClient:  &http.Client{Timeout: 3 * time.Second},
	}
}

func (d *DockerDriver) Name() string { return "docker" }

func containerName(instanceID string) string {
	return "aibrowser-" + strings.ReplaceAll(instanceID, "_", "-")
}

func (d *DockerDriver) Start(ctx context.Context, req StartRequest) (RuntimeInfo, error) {
	name := containerName(req.InstanceID)
	_ = d.Stop(ctx, req.InstanceID, name)

	hostProfileDir := filepath.Join(d.hostDataDir, filepath.FromSlash(req.ProfileSubpath))
	args := []string{
		"run", "-d",
		"--name", name,
		"--shm-size=" + d.shmSize,
		"--label", "aibrowser.managed=true",
		"--label", "aibrowser.instance-id=" + req.InstanceID,
		"--label", "aibrowser.profile-id=" + req.ProfileID,
		"-e", "AIBROWSER_TOKEN=" + req.BrowserToken,
		"-v", hostProfileDir + ":/data",
	}
	if d.useHostPort {
		args = append(args, "-p", "127.0.0.1::8080")
	}
	if d.network != "" {
		args = append(args, "--network", d.network)
	}
	if strings.TrimSpace(req.StartURL) != "" {
		args = append(args, "-e", "BROWSER_START_URL="+strings.TrimSpace(req.StartURL))
	}
	if strings.TrimSpace(req.URLAllowlist) != "" {
		args = append(args, "-e", "BROWSER_URL_ALLOWLIST="+strings.TrimSpace(req.URLAllowlist))
	}
	if strings.TrimSpace(req.ProxyServer) != "" {
		args = append(args, "-e", "BROWSER_PROXY="+strings.TrimSpace(req.ProxyServer))
	}
	args = append(args, d.image)

	if out, err := runDocker(ctx, args...); err != nil {
		return RuntimeInfo{}, fmt.Errorf("启动 Docker 浏览器容器失败: %w (%s)", err, strings.TrimSpace(out))
	}

	info, err := d.Inspect(ctx, req.InstanceID, name)
	if err != nil {
		_ = d.Stop(context.Background(), req.InstanceID, name)
		return RuntimeInfo{}, err
	}
	if !info.Running || info.Endpoint == "" {
		_ = d.Stop(context.Background(), req.InstanceID, name)
		return RuntimeInfo{}, fmt.Errorf("Docker 浏览器容器未正常运行: %s", info.Message)
	}
	if err := WaitHealthy(ctx, d.httpClient, info.Endpoint, 60*time.Second); err != nil {
		_ = d.Stop(context.Background(), req.InstanceID, name)
		return RuntimeInfo{}, fmt.Errorf("等待浏览器容器就绪超时: %w", err)
	}
	return info, nil
}

func (d *DockerDriver) Inspect(ctx context.Context, instanceID, runtimeName string) (RuntimeInfo, error) {
	if runtimeName == "" {
		runtimeName = containerName(instanceID)
	}
	out, err := runDocker(ctx, "inspect", runtimeName)
	if err != nil {
		if strings.Contains(strings.ToLower(out), "no such object") {
			return RuntimeInfo{RuntimeName: runtimeName, Running: false, Message: "容器不存在"}, nil
		}
		return RuntimeInfo{}, fmt.Errorf("查询 Docker 容器状态失败: %w", err)
	}
	var rows []struct {
		State struct {
			Status  string `json:"Status"`
			Running bool   `json:"Running"`
			Error   string `json:"Error"`
		} `json:"State"`
		NetworkSettings struct {
			IPAddress string `json:"IPAddress"`
			Ports     map[string][]struct {
				HostIP   string `json:"HostIp"`
				HostPort string `json:"HostPort"`
			} `json:"Ports"`
			Networks map[string]struct {
				IPAddress string `json:"IPAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) == 0 {
		return RuntimeInfo{}, fmt.Errorf("解析 Docker inspect 输出失败")
	}
	c := rows[0]
	var endpoint string
	if d.useHostPort {
		bindings := c.NetworkSettings.Ports["8080/tcp"]
		if len(bindings) > 0 && bindings[0].HostPort != "" {
			host := bindings[0].HostIP
			if host == "" || host == "0.0.0.0" {
				host = "127.0.0.1"
			}
			endpoint = "http://" + net.JoinHostPort(host, bindings[0].HostPort)
		}
	} else {
		ip := c.NetworkSettings.IPAddress
		if ip == "" {
			for _, netCfg := range c.NetworkSettings.Networks {
				if netCfg.IPAddress != "" {
					ip = netCfg.IPAddress
					break
				}
			}
		}
		if ip != "" {
			endpoint = "http://" + net.JoinHostPort(ip, "8080")
		}
	}
	return RuntimeInfo{
		RuntimeName: runtimeName,
		Endpoint:    endpoint,
		Running:     c.State.Running && endpoint != "",
		Message:     firstText(c.State.Error, c.State.Status),
	}, nil
}

func (d *DockerDriver) Stop(ctx context.Context, instanceID, runtimeName string) error {
	if runtimeName == "" {
		runtimeName = containerName(instanceID)
	}
	// 使用独立超时让 Chromium 优雅关闭并把 Cookies SQLite / LocalStorage 刷写落盘，不受 HTTP 请求提前断开影响
	stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, _ = runDocker(stopCtx, "stop", "-t", "15", runtimeName)
	out, err := runDocker(stopCtx, "rm", "-f", runtimeName)
	if err != nil && !strings.Contains(strings.ToLower(out), "no such container") {
		return fmt.Errorf("删除 Docker 浏览器容器失败: %w (%s)", err, strings.TrimSpace(out))
	}
	return nil
}

func runDocker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func firstText(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

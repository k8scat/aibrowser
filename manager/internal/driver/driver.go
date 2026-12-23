package driver

import (
	"context"
	"net/http"
	"time"
)

// StartRequest 定义启动一个真实 aibrowser 容器实例的参数。
type StartRequest struct {
	InstanceID     string
	ProfileID      string
	ProfileSubpath string // 相对于 DataDir 的子目录，如 profiles/prof_xxx
	BrowserToken   string
	StartURL       string
	URLAllowlist   string
	ProxyServer    string
}

// RuntimeInfo 表示底层容器或 Pod 的实时运行状态。
type RuntimeInfo struct {
	RuntimeName string // Docker 容器名或 K8s Pod 名
	Endpoint    string // 内部 HTTP 访问地址，如 http://127.0.0.1:32811 或 http://172.17.48.100:8080
	Running     bool
	Message     string
}

// Driver 抽象浏览器容器实例生命周期管理后端（Docker / Kubernetes）。
type Driver interface {
	Name() string
	Start(ctx context.Context, req StartRequest) (RuntimeInfo, error)
	Inspect(ctx context.Context, instanceID, runtimeName string) (RuntimeInfo, error)
	Stop(ctx context.Context, instanceID, runtimeName string) error
}

// WaitHealthy 轮询容器的 /healthz 接口直到 Chromium CDP 就绪。
func WaitHealthy(ctx context.Context, client *http.Client, endpoint string, timeout time.Duration) error {
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(800 * time.Millisecond)
	defer ticker.Stop()

	var lastErr error
	for {
		req, err := http.NewRequestWithContext(waitCtx, http.MethodGet, endpoint+"/healthz", nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = &statusError{code: resp.StatusCode}
		} else {
			lastErr = err
		}
		select {
		case <-waitCtx.Done():
			if lastErr != nil {
				return lastErr
			}
			return waitCtx.Err()
		case <-ticker.C:
		}
	}
}

type statusError struct {
	code int
}

func (e *statusError) Error() string {
	return "healthz returned non-200"
}

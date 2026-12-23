package driver

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/k8scat/aibrowser/manager/internal/config"
)

const (
	saTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	saCAPath    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// K8sDriver 通过集群内 ServiceAccount 直接调用本命名空间 Kubernetes Pod API 创建、查询和销毁真实的 aibrowser Pod。
// 使用标准库 HTTPS 客户端实现，避免引入庞大的 client-go 依赖树。
type K8sDriver struct {
	apiBaseURL      string
	tokenPath       string
	namespace       string
	nodeName        string
	managerPodName  string
	pvcName         string
	image           string
	imagePullSecret string
	shmSize         string
	reqCPU          string
	reqMem          string
	limCPU          string
	limMem          string
	extraLabels     map[string]string
	k8sClient       *http.Client
	probeClient     *http.Client
}

func NewK8sDriver(cfg config.Config) (*K8sDriver, error) {
	host := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST"))
	port := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_PORT"))
	apiBase := strings.TrimRight(strings.TrimSpace(os.Getenv("AIBROWSER_MANAGER_K8S_API_URL")), "/")
	if apiBase == "" {
		if host == "" || port == "" {
			return nil, fmt.Errorf("未检测到集群内 KUBERNETES_SERVICE_HOST/PORT 环境变量")
		}
		if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
			host = "[" + host + "]"
		}
		apiBase = "https://" + host + ":" + port
	}

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caBytes, err := os.ReadFile(saCAPath); err == nil && len(caBytes) > 0 {
		pool := x509.NewCertPool()
		if pool.AppendCertsFromPEM(caBytes) {
			tlsCfg.RootCAs = pool
		}
	}

	k8sClient := &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{TLSClientConfig: tlsCfg},
	}

	labels := map[string]string{
		"app.kubernetes.io/name":       "aibrowser-instance",
		"app.kubernetes.io/managed-by": "aibrowser-manager",
	}
	for k, v := range cfg.K8sPodLabels {
		labels[k] = v
	}

	shm := strings.TrimSpace(cfg.ShmSize)
	if shm == "" {
		shm = "1Gi"
	}

	return &K8sDriver{
		apiBaseURL:      apiBase,
		tokenPath:       saTokenPath,
		namespace:       cfg.K8sNamespace,
		nodeName:        cfg.K8sNodeName,
		managerPodName:  cfg.K8sPodName,
		pvcName:         cfg.K8sPVCName,
		image:           cfg.BrowserImage,
		imagePullSecret: cfg.K8sImagePullSecret,
		shmSize:         shm,
		reqCPU:          cfg.K8sRequestCPU,
		reqMem:          cfg.K8sRequestMemory,
		limCPU:          cfg.K8sLimitCPU,
		limMem:          cfg.K8sLimitMemory,
		extraLabels:     labels,
		k8sClient:       k8sClient,
		probeClient:     &http.Client{Timeout: 3 * time.Second},
	}, nil
}

func (d *K8sDriver) Name() string { return "kubernetes" }

func podName(instanceID string) string {
	clean := strings.ToLower(strings.ReplaceAll(instanceID, "_", "-"))
	return "aibrowser-" + clean
}

func (d *K8sDriver) Start(ctx context.Context, req StartRequest) (RuntimeInfo, error) {
	name := podName(req.InstanceID)
	_ = d.Stop(ctx, req.InstanceID, name)

	// 若未显式注入节点名，自动查询 manager 自身 Pod 所在节点，确保共享 RWO 云盘卷同节点挂载不触发 Multi-Attach 错误
	nodeName := d.nodeName
	if nodeName == "" && d.managerPodName != "" {
		if selfPod, code, err := d.getPod(ctx, d.managerPodName); err == nil && code == http.StatusOK {
			nodeName = selfPod.Spec.NodeName
		}
	}

	labels := make(map[string]string, len(d.extraLabels)+2)
	for k, v := range d.extraLabels {
		labels[k] = v
	}
	labels["aibrowser.io/instance-id"] = req.InstanceID
	labels["aibrowser.io/profile-id"] = req.ProfileID

	env := []map[string]string{
		{"name": "AIBROWSER_TOKEN", "value": req.BrowserToken},
		{"name": "TZ", "value": "Asia/Shanghai"},
	}
	if strings.TrimSpace(req.StartURL) != "" {
		env = append(env, map[string]string{"name": "BROWSER_START_URL", "value": strings.TrimSpace(req.StartURL)})
	}
	if strings.TrimSpace(req.URLAllowlist) != "" {
		env = append(env, map[string]string{"name": "BROWSER_URL_ALLOWLIST", "value": strings.TrimSpace(req.URLAllowlist)})
	}
	if strings.TrimSpace(req.ProxyServer) != "" {
		env = append(env, map[string]string{"name": "BROWSER_PROXY", "value": strings.TrimSpace(req.ProxyServer)})
	}

	runAsNonRoot := true
	allowPrivEsc := false
	uid := int64(1000)

	podSpec := map[string]any{
		"automountServiceAccountToken":  false,
		"restartPolicy":                 "Always",
		"terminationGracePeriodSeconds": 15,
		"securityContext": map[string]any{
			"runAsNonRoot":        runAsNonRoot,
			"runAsUser":           uid,
			"runAsGroup":          uid,
			"fsGroup":             uid,
			"fsGroupChangePolicy": "OnRootMismatch",
		},
		"volumes": []map[string]any{
			{
				"name": "profile-data",
				"persistentVolumeClaim": map[string]any{
					"claimName": d.pvcName,
				},
			},
			{
				"name": "dshm",
				"emptyDir": map[string]any{
					"medium":    "Memory",
					"sizeLimit": d.shmSize,
				},
			},
		},
		"containers": []map[string]any{
			{
				"name":            "aibrowser",
				"image":           d.image,
				"imagePullPolicy": "IfNotPresent",
				"ports": []map[string]any{
					{"name": "http", "containerPort": 8080, "protocol": "TCP"},
				},
				"env": env,
				"volumeMounts": []map[string]any{
					{
						"name":      "profile-data",
						"mountPath": "/data",
						"subPath":   req.ProfileSubpath,
					},
					{
						"name":      "dshm",
						"mountPath": "/dev/shm",
					},
				},
				"resources": map[string]any{
					"requests": map[string]string{
						"cpu":    d.reqCPU,
						"memory": d.reqMem,
					},
					"limits": map[string]string{
						"cpu":    d.limCPU,
						"memory": d.limMem,
					},
				},
				"readinessProbe": map[string]any{
					"httpGet":          map[string]any{"path": "/healthz", "port": 8080},
					"periodSeconds":    3,
					"timeoutSeconds":   3,
					"failureThreshold": 5,
				},
				"livenessProbe": map[string]any{
					"httpGet":             map[string]any{"path": "/healthz", "port": 8080},
					"initialDelaySeconds": 15,
					"periodSeconds":       10,
					"timeoutSeconds":      3,
					"failureThreshold":    3,
				},
				"securityContext": map[string]any{
					"allowPrivilegeEscalation": allowPrivEsc,
					"runAsNonRoot":             runAsNonRoot,
					"runAsUser":                uid,
					"runAsGroup":               uid,
				},
			},
		},
	}

	if nodeName != "" {
		podSpec["nodeSelector"] = map[string]string{
			"kubernetes.io/hostname": nodeName,
		}
	}
	if d.imagePullSecret != "" {
		podSpec["imagePullSecrets"] = []map[string]string{{"name": d.imagePullSecret}}
	}

	manifest := map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      name,
			"namespace": d.namespace,
			"labels":    labels,
		},
		"spec": podSpec,
	}

	raw, code, err := d.doK8s(ctx, http.MethodPost, d.podsURL(""), manifest)
	if err != nil {
		return RuntimeInfo{}, fmt.Errorf("调用 K8s 创建浏览器 Pod 失败: %w", err)
	}
	if code < 200 || code >= 300 {
		return RuntimeInfo{}, fmt.Errorf("K8s 创建浏览器 Pod 返回 HTTP %d: %s", code, compactK8sError(raw))
	}

	// 等待 Pod 拿到 PodIP 并变为 Running
	waitCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var info RuntimeInfo
	for {
		var inspectErr error
		info, inspectErr = d.Inspect(waitCtx, req.InstanceID, name)
		if inspectErr == nil && info.Running && info.Endpoint != "" {
			break
		}
		select {
		case <-waitCtx.Done():
			_ = d.Stop(context.Background(), req.InstanceID, name)
			if inspectErr != nil {
				return RuntimeInfo{}, fmt.Errorf("等待浏览器 Pod 启动失败: %w", inspectErr)
			}
			return RuntimeInfo{}, fmt.Errorf("等待浏览器 Pod 就绪超时 (当前状态: %s)", info.Message)
		case <-time.After(time.Second):
		}
	}

	if err := WaitHealthy(ctx, d.probeClient, info.Endpoint, 60*time.Second); err != nil {
		_ = d.Stop(context.Background(), req.InstanceID, name)
		return RuntimeInfo{}, fmt.Errorf("等待浏览器 Pod /healthz 就绪超时: %w", err)
	}
	return info, nil
}

func (d *K8sDriver) Inspect(ctx context.Context, instanceID, runtimeName string) (RuntimeInfo, error) {
	if runtimeName == "" {
		runtimeName = podName(instanceID)
	}
	pod, code, err := d.getPod(ctx, runtimeName)
	if err != nil {
		return RuntimeInfo{}, err
	}
	if code == http.StatusNotFound {
		return RuntimeInfo{RuntimeName: runtimeName, Running: false, Message: "Pod 不存在"}, nil
	}
	if code < 200 || code >= 300 {
		return RuntimeInfo{}, fmt.Errorf("查询 Pod %s 返回 HTTP %d", runtimeName, code)
	}
	if pod.Metadata.DeletionTimestamp != "" {
		return RuntimeInfo{RuntimeName: runtimeName, Running: false, Message: "正在销毁"}, nil
	}
	endpoint := ""
	if pod.Status.PodIP != "" {
		endpoint = "http://" + pod.Status.PodIP + ":8080"
	}
	running := pod.Status.Phase == "Running" && endpoint != ""
	msg := pod.Status.Phase
	if pod.Status.Message != "" {
		msg = pod.Status.Message
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			msg = cs.State.Waiting.Reason
			if cs.State.Waiting.Message != "" {
				msg += ": " + cs.State.Waiting.Message
			}
		}
	}
	return RuntimeInfo{
		RuntimeName: runtimeName,
		Endpoint:    endpoint,
		Running:     running,
		Message:     msg,
	}, nil
}

func (d *K8sDriver) Stop(ctx context.Context, instanceID, runtimeName string) error {
	if runtimeName == "" {
		runtimeName = podName(instanceID)
	}
	grace := int64(20)
	opts := map[string]any{
		"apiVersion":         "v1",
		"kind":               "DeleteOptions",
		"gracePeriodSeconds": grace,
		"propagationPolicy":  "Foreground",
	}
	raw, code, err := d.doK8s(ctx, http.MethodDelete, d.podsURL(runtimeName), opts)
	if err != nil {
		return fmt.Errorf("删除浏览器 Pod 失败: %w", err)
	}
	if code == http.StatusNotFound {
		return nil
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("删除浏览器 Pod 返回 HTTP %d: %s", code, compactK8sError(raw))
	}

	// 等待 Pod 彻底消失，释放对 Profile 目录的占用锁
	waitCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		_, st, err := d.getPod(waitCtx, runtimeName)
		if err == nil && st == http.StatusNotFound {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return nil
		case <-time.After(800 * time.Millisecond):
		}
	}
}

type k8sPodObject struct {
	Metadata struct {
		Name              string `json:"name"`
		DeletionTimestamp string `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		NodeName string `json:"nodeName"`
	} `json:"spec"`
	Status struct {
		Phase             string `json:"phase"`
		PodIP             string `json:"podIP"`
		Message           string `json:"message"`
		ContainerStatuses []struct {
			Ready bool `json:"ready"`
			State struct {
				Waiting *struct {
					Reason  string `json:"reason"`
					Message string `json:"message"`
				} `json:"waiting"`
			} `json:"state"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

func (d *K8sDriver) getPod(ctx context.Context, name string) (k8sPodObject, int, error) {
	var pod k8sPodObject
	raw, code, err := d.doK8s(ctx, http.MethodGet, d.podsURL(name), nil)
	if err != nil || code < 200 || code >= 300 {
		return pod, code, err
	}
	if err := json.Unmarshal(raw, &pod); err != nil {
		return pod, code, err
	}
	return pod, code, nil
}

func (d *K8sDriver) podsURL(name string) string {
	base := d.apiBaseURL + "/api/v1/namespaces/" + url.PathEscape(d.namespace) + "/pods"
	if name != "" {
		base += "/" + url.PathEscape(name)
	}
	return base
}

func (d *K8sDriver) doK8s(ctx context.Context, method, fullURL string, body any) ([]byte, int, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tokenBytes, err := os.ReadFile(d.tokenPath); err == nil {
		if tok := strings.TrimSpace(string(tokenBytes)); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	} else if envTok := strings.TrimSpace(os.Getenv("AIBROWSER_MANAGER_K8S_BEARER_TOKEN")); envTok != "" {
		req.Header.Set("Authorization", "Bearer "+envTok)
	}
	resp, err := d.k8sClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}

func compactK8sError(raw []byte) string {
	var status struct {
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}
	if json.Unmarshal(raw, &status) == nil && strings.TrimSpace(status.Message) != "" {
		return strings.TrimSpace(status.Message)
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 300 {
		return s[:300]
	}
	return s
}

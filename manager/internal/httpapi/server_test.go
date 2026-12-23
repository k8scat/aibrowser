package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/k8scat/aibrowser/manager/internal/driver"
	"github.com/k8scat/aibrowser/manager/internal/httpapi"
	"github.com/k8scat/aibrowser/manager/internal/service"
	"github.com/k8scat/aibrowser/manager/internal/store"
)

type fakeDriver struct {
	mu         sync.Mutex
	upstreamURL string
	containers map[string]driver.StartRequest
}

func (f *fakeDriver) Name() string { return "fake" }

func (f *fakeDriver) Start(_ context.Context, req driver.StartRequest) (driver.RuntimeInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.containers == nil {
		f.containers = map[string]driver.StartRequest{}
	}
	f.containers["fake-"+req.InstanceID] = req
	return driver.RuntimeInfo{
		RuntimeName: "fake-" + req.InstanceID,
		Endpoint:    f.upstreamURL,
		Running:     true,
	}, nil
}

func (f *fakeDriver) Inspect(_ context.Context, instanceID, runtimeName string) (driver.RuntimeInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if runtimeName == "" {
		runtimeName = "fake-" + instanceID
	}
	if _, ok := f.containers[runtimeName]; !ok {
		return driver.RuntimeInfo{RuntimeName: runtimeName, Running: false}, nil
	}
	return driver.RuntimeInfo{
		RuntimeName: runtimeName,
		Endpoint:    f.upstreamURL,
		Running:     true,
	}, nil
}

func (f *fakeDriver) Stop(_ context.Context, instanceID, runtimeName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if runtimeName == "" {
		runtimeName = "fake-" + instanceID
	}
	delete(f.containers, runtimeName)
	return nil
}

func TestProfilePersistenceAndInstanceRemountLifecycle(t *testing.T) {
	dataDir := t.TempDir()
	// 预置一个旧版单容器遗留的 /data/profile，验证自动纳管
	if err := os.MkdirAll(filepath.Join(dataDir, "profile", "Default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "profile", "Default", "Cookies"), []byte("cookie-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	var expectedBrowserToken string
	var tokenMu sync.Mutex
	fakeBrowser := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenMu.Lock()
		tok := expectedBrowserToken
		tokenMu.Unlock()
		if tok != "" && r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/json/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Browser":"Chrome/136.0","webSocketDebuggerUrl":"ws://` + r.Host + `/devtools/browser/abc-123"}`))
		case "/vnc/vnc.html":
			_, _ = w.Write([]byte("<html>noVNC UI</html>"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeBrowser.Close()

	st, err := store.Open(dataDir, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	drv := &fakeDriver{upstreamURL: fakeBrowser.URL}
	mgr := service.New(st, drv, 4, nil)
	apiSrv := httptest.NewServer(httpapi.NewServer(mgr, "secret-api-token"))
	defer apiSrv.Close()

	call := func(method, path, body string) (*http.Response, []byte) {
		t.Helper()
		var rdr *bytes.Reader
		if body != "" {
			rdr = bytes.NewReader([]byte(body))
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, err := http.NewRequest(method, apiSrv.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret-api-token")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp, buf.Bytes()
	}

	// 1. 验证历史 Profile 自动纳管
	resp, raw := call(http.MethodGet, "/v1/profiles", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list profiles: %d %s", resp.StatusCode, raw)
	}
	var pList struct {
		Profiles []struct {
			ProfileID        string `json:"profile_id"`
			Name             string `json:"name"`
			ActiveInstanceID string `json:"active_instance_id"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal(raw, &pList); err != nil || len(pList.Profiles) != 1 {
		t.Fatalf("expected 1 adopted profile, got: %s", raw)
	}
	adoptedID := pList.Profiles[0].ProfileID

	// 2. 挂载该 Profile 启动浏览器容器实例 1
	resp, raw = call(http.MethodPost, "/v1/instances", `{"name":"实例一","profile_id":"`+adoptedID+`"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create instance 1: %d %s", resp.StatusCode, raw)
	}
	var inst1 struct {
		InstanceID string `json:"instance_id"`
		ProfileID  string `json:"profile_id"`
		Status     string `json:"status"`
		HandoffURL string `json:"handoff_url"`
		CDPPath    string `json:"cdp_path"`
	}
	if err := json.Unmarshal(raw, &inst1); err != nil {
		t.Fatal(err)
	}
	if inst1.ProfileID != adoptedID || inst1.Status != "running" || inst1.HandoffURL == "" {
		t.Fatalf("unexpected instance 1: %+v", inst1)
	}

	drv.mu.Lock()
	tokenMu.Lock()
	expectedBrowserToken = drv.containers["fake-"+inst1.InstanceID].BrowserToken
	tokenMu.Unlock()
	drv.mu.Unlock()

	// 3. 同一 Profile 不能被第二个容器同时挂载，也不能在挂载中直接删除 Profile
	resp, _ = call(http.MethodPost, "/v1/instances", `{"name":"冲突实例","profile_id":"`+adoptedID+`"}`)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 when mounting in-use profile, got %d", resp.StatusCode)
	}
	resp, _ = call(http.MethodDelete, "/v1/profiles/"+adoptedID, "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 when deleting mounted profile, got %d", resp.StatusCode)
	}

	// 4. 验证 CDP 网关自动注入容器 Bearer 令牌并改写 webSocketDebuggerUrl 路径（支持实例 ID 与 Profile ID 双路由）
	resp, raw = call(http.MethodGet, inst1.CDPPath+"/json/version", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), inst1.CDPPath+"/devtools/browser/abc-123") {
		t.Fatalf("cdp proxy rewrite failed: %d %s", resp.StatusCode, raw)
	}
	profCDP := "/v1/profiles/" + adoptedID + "/cdp"
	resp, raw = call(http.MethodGet, profCDP+"/json/version", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), profCDP+"/devtools/browser/abc-123") {
		t.Fatalf("profile cdp proxy rewrite failed: %d %s", resp.StatusCode, raw)
	}

	// 5. 验证 handoff 页面内嵌的 noVNC path 参数为相对路径 path=websockify（避免 noVNC 1.6 拼接出重复前缀）以及 noVNC 网关反代
	handoffReq, err := http.NewRequest(http.MethodGet, apiSrv.URL+inst1.HandoffURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	handoffResp, err := http.DefaultClient.Do(handoffReq)
	if err != nil {
		t.Fatal(err)
	}
	handoffHTML, _ := io.ReadAll(handoffResp.Body)
	_ = handoffResp.Body.Close()
	wantSrc := `/v1/instances/` + inst1.InstanceID + `/novnc/vnc.html?autoconnect=1&resize=scale&reconnect=1&path=websockify`
	if handoffResp.StatusCode != http.StatusOK || !strings.Contains(string(handoffHTML), wantSrc) {
		t.Fatalf("handoff iframe src mismatch: status=%d html=%s", handoffResp.StatusCode, handoffHTML)
	}

	resp, raw = call(http.MethodGet, "/v1/instances/"+inst1.InstanceID+"/novnc/vnc.html", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "noVNC UI") {
		t.Fatalf("novnc proxy failed: %d %s", resp.StatusCode, raw)
	}

	// 6. 删除浏览器容器实例 1，验证容器销毁但 Profile 数据完整保留
	resp, raw = call(http.MethodDelete, "/v1/instances/"+inst1.InstanceID, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete instance 1: %d %s", resp.StatusCode, raw)
	}
	cookieFile := filepath.Join(dataDir, "profiles", adoptedID, "profile", "Default", "Cookies")
	if b, err := os.ReadFile(cookieFile); err != nil || string(b) != "cookie-bytes" {
		t.Fatalf("profile data was not preserved after deleting container: %v", err)
	}

	// 7. 重新创建新的浏览器容器实例 2 并重新挂载同一个 Profile
	tokenMu.Lock()
	expectedBrowserToken = ""
	tokenMu.Unlock()
	resp, raw = call(http.MethodPost, "/v1/instances", `{"name":"重挂载实例","profile_id":"`+adoptedID+`"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("remount profile on new container failed: %d %s", resp.StatusCode, raw)
	}
	var inst2 struct {
		InstanceID string `json:"instance_id"`
		ProfileID  string `json:"profile_id"`
	}
	_ = json.Unmarshal(raw, &inst2)
	if inst2.InstanceID == inst1.InstanceID || inst2.ProfileID != adoptedID {
		t.Fatalf("unexpected remounted instance: %+v", inst2)
	}

	// 8. 销毁实例 2 后，空闲的 Profile 可以被显式删除
	resp, _ = call(http.MethodDelete, "/v1/instances/"+inst2.InstanceID, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete instance 2 failed: %d", resp.StatusCode)
	}
	resp, _ = call(http.MethodDelete, "/v1/profiles/"+adoptedID, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete idle profile failed: %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "profiles", adoptedID)); !os.IsNotExist(err) {
		t.Fatalf("profile directory should be removed after deleting profile")
	}
}

package httpapi

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"

	"github.com/k8scat/aibrowser/manager/internal/service"
	"github.com/k8scat/aibrowser/manager/internal/store"
)

// Server 提供 aibrowser-manager 的 REST 控制面、noVNC 远程接管网关与 CDP 代理网关。
type Server struct {
	mgr      *service.Manager
	apiToken string
	mux      *http.ServeMux
}

func NewServer(mgr *service.Manager, apiToken string) *Server {
	s := &Server{
		mgr:      mgr,
		apiToken: strings.TrimSpace(apiToken),
		mux:      http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /readyz", s.handleHealth)

	// Profile 管理 API
	s.mux.HandleFunc("GET /v1/profiles", s.auth(s.handleListProfiles))
	s.mux.HandleFunc("POST /v1/profiles", s.auth(s.handleCreateProfile))
	s.mux.HandleFunc("GET /v1/profiles/{profileID}", s.auth(s.handleGetProfile))
	s.mux.HandleFunc("PATCH /v1/profiles/{profileID}", s.auth(s.handleUpdateProfile))
	s.mux.HandleFunc("DELETE /v1/profiles/{profileID}", s.auth(s.handleDeleteProfile))

	// 浏览器容器实例生命周期 API
	s.mux.HandleFunc("GET /v1/instances", s.auth(s.handleListInstances))
	s.mux.HandleFunc("POST /v1/instances", s.auth(s.handleCreateInstance))
	s.mux.HandleFunc("GET /v1/instances/{instanceID}", s.auth(s.handleGetInstance))
	s.mux.HandleFunc("DELETE /v1/instances/{instanceID}", s.auth(s.handleDeleteInstance))

	// 人工接管页面（本身由一次性随机 handoff token 保护，也兼容上层网关代理）
	s.mux.HandleFunc("GET /v1/instances/{instanceID}/handoff/{token}", s.handleHandoff)
	// noVNC 静态资源与 websockify WebSocket 网关代理
	s.mux.HandleFunc("GET /v1/instances/{instanceID}/novnc/{rest...}", s.authOrHandoffCookie(s.handleProxyNoVNC))

	// 容器内置 API 网关（透传单容器内的 /v1/file/*、/v1/display/*、/v1/browser/*）
	s.mux.HandleFunc("/v1/instances/{instanceID}/api/{rest...}", s.auth(s.handleProxyRuntimeAPI))
	s.mux.HandleFunc("/v1/profiles/{profileID}/api/{rest...}", s.auth(s.handleProxyProfileRuntimeAPI))

	// CDP HTTP & WebSocket 统一接入网关（支持按实例 ID 或按当前挂载的 Profile ID 连接）
	s.mux.HandleFunc("/v1/instances/{instanceID}/cdp", s.auth(s.handleProxyCDP))
	s.mux.HandleFunc("/v1/instances/{instanceID}/cdp/{rest...}", s.auth(s.handleProxyCDP))
	s.mux.HandleFunc("/v1/profiles/{profileID}/cdp", s.auth(s.handleProxyProfileCDP))
	s.mux.HandleFunc("/v1/profiles/{profileID}/cdp/{rest...}", s.auth(s.handleProxyProfileCDP))
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"driver": s.mgr.DriverName(),
	})
}

func (s *Server) checkBearer(r *http.Request) bool {
	if s.apiToken == "" {
		return true
	}
	const prefix = "Bearer "
	hdr := r.Header.Get("Authorization")
	if strings.HasPrefix(hdr, prefix) {
		got := strings.TrimSpace(hdr[len(prefix):])
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.apiToken)) == 1 {
			return true
		}
	}
	if q := r.URL.Query().Get("token"); q != "" {
		if subtle.ConstantTimeCompare([]byte(q), []byte(s.apiToken)) == 1 {
			return true
		}
	}
	return false
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkBearer(r) {
			writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "未授权的访问请求")
			return
		}
		next(w, r)
	}
}

func (s *Server) authOrHandoffCookie(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.checkBearer(r) {
			next(w, r)
			return
		}
		instID := r.PathValue("instanceID")
		if c, err := r.Cookie("aibrowser_handoff_" + instID); err == nil && c.Value != "" {
			if inst, err := s.mgr.LookupRunningTarget(r.Context(), instID); err == nil {
				if subtle.ConstantTimeCompare([]byte(c.Value), []byte(inst.HandoffToken)) == 1 {
					next(w, r)
					return
				}
			}
		}
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "未授权的 noVNC 访问")
	}
}

func (s *Server) handleListProfiles(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"profiles": s.mgr.ListProfiles(),
	})
}

func (s *Server) handleGetProfile(w http.ResponseWriter, r *http.Request) {
	p, err := s.mgr.GetProfile(r.PathValue("profileID"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleCreateProfile(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Tags        []string `json:"tags"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	p, err := s.mgr.CreateProfile(in.Name, in.Description, in.Tags)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *Server) handleUpdateProfile(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name        *string   `json:"name"`
		Description *string   `json:"description"`
		Tags        *[]string `json:"tags"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	p, err := s.mgr.UpdateProfile(r.PathValue("profileID"), in.Name, in.Description, in.Tags)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleDeleteProfile(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.DeleteProfile(r.PathValue("profileID")); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleListInstances(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"instances": s.mgr.ListInstances(r.Context()),
	})
}

func (s *Server) handleCreateInstance(w http.ResponseWriter, r *http.Request) {
	var in service.CreateInstanceInput
	if !decodeBody(w, r, &in) {
		return
	}
	inst, err := s.mgr.CreateInstance(r.Context(), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, inst)
}

func (s *Server) handleGetInstance(w http.ResponseWriter, r *http.Request) {
	inst, err := s.mgr.GetInstance(r.Context(), r.PathValue("instanceID"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, inst)
}

func (s *Server) handleDeleteInstance(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.DeleteInstance(r.Context(), r.PathValue("instanceID")); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true, "profile_preserved": true})
}

func (s *Server) handleHandoff(w http.ResponseWriter, r *http.Request) {
	instID := r.PathValue("instanceID")
	token := r.PathValue("token")
	inst, err := s.mgr.LookupRunningTarget(r.Context(), instID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if inst.HandoffToken == "" || subtle.ConstantTimeCompare([]byte(token), []byte(inst.HandoffToken)) != 1 {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "接管链接无效或已过期")
		return
	}

	// 设置实例级 HttpOnly Cookie，使后续浏览器直接打开时也能加载该实例的 noVNC 资源与 websockify
	http.SetCookie(w, &http.Cookie{
		Name:     "aibrowser_handoff_" + inst.InstanceID,
		Value:    inst.HandoffToken,
		Path:     "/v1/instances/" + inst.InstanceID + "/novnc/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	proxyPrefix := "/v1/instances/" + url.PathEscape(inst.InstanceID) + "/novnc/"
	wsPath := strings.TrimPrefix(proxyPrefix+"websockify", "/")
	novncSrc := proxyPrefix + "vnc.html?autoconnect=1&resize=scale&reconnect=1&path=" + url.QueryEscape(wsPath)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>%s - Browser Handoff</title><style>html,body,iframe{margin:0;width:100%%;height:100%%;border:0;background:#111}</style><iframe src="%s" allow="clipboard-read; clipboard-write"></iframe>`, htmlEscape(inst.Name), novncSrc)
}

func (s *Server) handleProxyNoVNC(w http.ResponseWriter, r *http.Request) {
	inst, err := s.mgr.LookupRunningTarget(r.Context(), r.PathValue("instanceID"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	targetURL, err := url.Parse(inst.Endpoint)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UPSTREAM_INVALID", "容器实例内部地址无效")
		return
	}
	rest := strings.TrimLeft(r.PathValue("rest"), "/")
	if rest == "" {
		rest = "vnc.html"
	}
	upstreamPath := "/vnc/" + rest
	s.reverseProxy(w, r, targetURL, inst.BrowserToken, upstreamPath, "")
}

func (s *Server) handleProxyCDP(w http.ResponseWriter, r *http.Request) {
	instID := r.PathValue("instanceID")
	inst, err := s.mgr.LookupRunningTarget(r.Context(), instID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	targetURL, err := url.Parse(inst.Endpoint)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UPSTREAM_INVALID", "容器实例内部地址无效")
		return
	}
	rest := strings.TrimLeft(r.PathValue("rest"), "/")
	upstreamPath := "/" + rest
	if strings.HasSuffix(r.URL.Path, "/") && upstreamPath != "/" && !strings.HasSuffix(upstreamPath, "/") {
		upstreamPath += "/"
	}
	cdpPrefix := "/v1/instances/" + url.PathEscape(instID) + "/cdp"
	s.reverseProxy(w, r, targetURL, inst.BrowserToken, upstreamPath, cdpPrefix)
}

func (s *Server) handleProxyRuntimeAPI(w http.ResponseWriter, r *http.Request) {
	inst, err := s.mgr.LookupRunningTarget(r.Context(), r.PathValue("instanceID"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	targetURL, err := url.Parse(inst.Endpoint)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UPSTREAM_INVALID", "容器实例内部地址无效")
		return
	}
	rest := strings.TrimLeft(r.PathValue("rest"), "/")
	s.reverseProxy(w, r, targetURL, inst.BrowserToken, "/v1/"+rest, "")
}

func (s *Server) handleProxyProfileRuntimeAPI(w http.ResponseWriter, r *http.Request) {
	inst, err := s.mgr.LookupRunningByProfile(r.Context(), r.PathValue("profileID"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	targetURL, err := url.Parse(inst.Endpoint)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UPSTREAM_INVALID", "容器实例内部地址无效")
		return
	}
	rest := strings.TrimLeft(r.PathValue("rest"), "/")
	s.reverseProxy(w, r, targetURL, inst.BrowserToken, "/v1/"+rest, "")
}

func (s *Server) handleProxyProfileCDP(w http.ResponseWriter, r *http.Request) {
	profID := r.PathValue("profileID")
	inst, err := s.mgr.LookupRunningByProfile(r.Context(), profID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	targetURL, err := url.Parse(inst.Endpoint)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UPSTREAM_INVALID", "容器实例内部地址无效")
		return
	}
	rest := strings.TrimLeft(r.PathValue("rest"), "/")
	upstreamPath := "/" + rest
	if strings.HasSuffix(r.URL.Path, "/") && upstreamPath != "/" && !strings.HasSuffix(upstreamPath, "/") {
		upstreamPath += "/"
	}
	cdpPrefix := "/v1/profiles/" + url.PathEscape(profID) + "/cdp"
	s.reverseProxy(w, r, targetURL, inst.BrowserToken, upstreamPath, cdpPrefix)
}

func (s *Server) reverseProxy(w http.ResponseWriter, r *http.Request, targetURL *url.URL, browserToken, upstreamPath, cdpPrefix string) {
	baseTarget := *targetURL
	baseTarget.Path = ""
	baseTarget.RawPath = ""

	proxy := httputil.NewSingleHostReverseProxy(&baseTarget)
	origDirector := proxy.Director
	incomingHost := r.Host
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.URL.Path = upstreamPath
		req.URL.RawPath = ""
		req.Host = baseTarget.Host
		if browserToken != "" {
			req.Header.Set("Authorization", "Bearer "+browserToken)
		}
	}
	if cdpPrefix != "" && strings.HasPrefix(upstreamPath, "/json") {
		proxy.ModifyResponse = func(resp *http.Response) error {
			if resp.StatusCode != http.StatusOK || incomingHost == "" {
				return nil
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			if err != nil {
				return err
			}
			_ = resp.Body.Close()
			// 将容器内返回的 ws://<podIP:8080>/devtools/... 改写为经 manager 网关路由的 ws://<managerHost>/v1/instances/<id>/cdp/devtools/...
			replaced := bytes.ReplaceAll(raw,
				[]byte(baseTarget.Host+"/devtools/"),
				[]byte(incomingHost+cdpPrefix+"/devtools/"),
			)
			replaced = bytes.ReplaceAll(replaced,
				[]byte("localhost/devtools/"),
				[]byte(incomingHost+cdpPrefix+"/devtools/"),
			)
			resp.Body = io.NopCloser(bytes.NewReader(replaced))
			resp.ContentLength = int64(len(replaced))
			resp.Header.Set("Content-Length", strconv.Itoa(len(replaced)))
			return nil
		}
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		writeError(w, http.StatusBadGateway, "UPSTREAM_UNREACHABLE", "浏览器容器实例暂时不可达")
	}
	proxy.ServeHTTP(w, r)
}

func decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "请求 JSON 格式不正确")
		return false
	}
	return true
}

func writeServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
	case errors.Is(err, store.ErrProfileInUse), errors.Is(err, service.ErrInstanceBusy):
		writeError(w, http.StatusConflict, "CONFLICT", err.Error())
	case errors.Is(err, service.ErrInstanceLimit):
		writeError(w, http.StatusTooManyRequests, "INSTANCE_LIMIT_REACHED", err.Error())
	case errors.Is(err, service.ErrInstanceStopped):
		writeError(w, http.StatusConflict, "INSTANCE_NOT_RUNNING", err.Error())
	case errors.Is(err, store.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}

func htmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
	return r.Replace(s)
}

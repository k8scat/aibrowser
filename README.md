# aibrowser

有界面 Chromium 容器运行时与多实例 Profile 编排套件。自动化程序通过 CDP 连接，人工通过浏览器里的 noVNC 接管，两边操作的是同一个有头浏览器、同一个持久化 Profile。

适合需要长期保持登录、偶尔人工处理验证码或滑块的各类自动化场景：Profile 数据持久化在磁盘/卷上，浏览器容器实例可以随时创建、销毁释放资源，并在需要时重新挂载已有 Profile 恢复全部登录态。

预构建多架构镜像（`linux/amd64`、`linux/arm64`，按 Git tag 发布）：

- 浏览器运行时：`ghcr.io/k8scat/aibrowser`
- 实例与 Profile 管理服务：`ghcr.io/k8scat/aibrowser-manager`

---

## 组件一：`aibrowser`（单容器浏览器运行时）

### 结构

```
8080 (nginx，唯一对外端口，令牌鉴权)
 ├─ /healthz              → 9222/json/version（不鉴权）
 ├─ /json/*、/devtools/*  → 127.0.0.1:9222   Chromium CDP
 ├─ /v1/*                 → 127.0.0.1:18080  文件、桌面录屏与浏览器状态接口
 ├─ /?token=…             → 写 Cookie 后跳转 noVNC
 ├─ /vnc/*                → /usr/share/novnc 静态页
 └─ /websockify           → 127.0.0.1:6080 websockify → 127.0.0.1:5900 Xvnc
```

进程由 supervisord 管理，崩溃后自动拉起：`Xvnc :99` → `openbox` → `chromium` → `aibrowser-api` → `websockify` → `nginx`。所有进程都以 uid 1000（`browser`）运行。

### 单容器快速启动

```bash
export AIBROWSER_TOKEN=$(openssl rand -hex 16)
docker run -d --name aibrowser -p 127.0.0.1:8080:8080 --shm-size=1g \
  -e AIBROWSER_TOKEN=$AIBROWSER_TOKEN -v aibrowser-data:/data ghcr.io/k8scat/aibrowser:latest
```

- 人工接管：浏览器打开 `http://127.0.0.1:8080/?token=$AIBROWSER_TOKEN`
- 自动化（Playwright）：

```js
const browser = await chromium.connectOverCDP("http://127.0.0.1:8080", {
  headers: { Authorization: `Bearer ${process.env.AIBROWSER_TOKEN}` },
});
const context = browser.contexts()[0]; // 持久化 profile 的默认 context，不要 newContext()
```

`browser.close()` 只断开 CDP 连接，不会关掉容器里的浏览器。

### 运行时内置 HTTP 接口

所有 `/v1/*` 接口均通过 `8080` 端口对外提供，鉴权方式与 CDP 一致（`Authorization: Bearer $AIBROWSER_TOKEN`、Cookie `aibrowser_token` 或 `?token=`）。所有文件类路径均限定在 `/data` 下，且禁止通过文件接口直接读写 `/data/profile`。

#### 文件上传、下载与列表

- `POST /v1/file/upload`：支持 `multipart/form-data`（字段 `file` 与可选 `path`，默认保存到 `/data/uploads/<文件名>`）、`application/octet-stream`（配合 `?path=`）以及 JSON（`path`、`content`、`encoding: "utf-8" | "base64"`）。
- `GET /v1/file/list?path=/data/downloads`（或 `POST /v1/file/list`）：列出目录内容，默认列出 `/data/downloads`。
- `GET /v1/file/download?path=/data/downloads/report.pdf`：下载文件流（支持 `HEAD` 与 `Range` 分片请求）。
- `POST /v1/file/delete`（或 `DELETE /v1/file/delete?path=…`）：删除指定文件。

#### 桌面录屏

- `POST /v1/display/record`：基于 `ffmpeg` 录制整个 X11 桌面并输出 H.264 MP4，`action` 支持 `start`、`status`、`stop`；`start` 可选参数：`save_path`（默认 `/data/recordings/recording_<时间戳>.mp4`）、`fps`（1–30，默认 `10`）、`crf`（0–51，默认 `28`）、`max_duration`（秒，上限受 `AIBROWSER_RECORD_MAX_DURATION` 控制）。
- `GET /v1/display/recordings`：列出 `/data/recordings` 下的录屏文件，停止后可通过 `/v1/file/download` 下载。

#### 浏览器状态导入导出与 Cookies

状态 JSON 格式与 Playwright `storageState`（`{ "cookies": [...], "origins": [{ "origin": "...", "localStorage": [...] }] }`）完全兼容：

- `GET /v1/browser/state`：导出当前浏览器的全部 Cookies 与已存储域名的 `localStorage`。
- `POST /v1/browser/state/save`：导出状态；传入 `{"path": "states/account.json"}` 时写入 `/data/states/account.json`，不传 `path` 时直接在响应中返回 `state`。
- `POST /v1/browser/state/load`：从 `{"path": "states/account.json"}` 或内联 `{"state": {...}}` 恢复 Cookies 与 `localStorage`（`clear_existing` 默认为 `true`，设为 `false` 可增量合并）。
- `GET /v1/browser/cookies`（可选 `?urls=` 过滤）、`POST /v1/browser/cookies`、`DELETE /v1/browser/cookies`（传 `name` 精确删除单个 Cookie，不传则清空全部 Cookies）。

### 运行时环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `AIBROWSER_TOKEN` | 必填 | 至少 24 位，字母、数字、`_`、`-`。支持 `Authorization: Bearer`、Cookie `aibrowser_token`、`?token=` 三种方式 |
| `AIBROWSER_AUTH_DISABLED` | `false` | 设为 `true` 关闭鉴权，只能在本机调试时用 |
| `AIBROWSER_MAX_UPLOAD_SIZE` | `100m` | 文件上传与状态导入的最大请求体大小（同步作用于 nginx `client_max_body_size`） |
| `AIBROWSER_RECORD_MAX_DURATION` | `600` | 单次桌面录屏的最大时长上限（秒） |
| `SCREEN_WIDTH` / `SCREEN_HEIGHT` | `1440` / `900` | 虚拟屏幕和浏览器窗口尺寸 |
| `BROWSER_LANG` | `zh-CN` | 浏览器界面语言和 `Accept-Language` |
| `BROWSER_START_URL` | `about:blank` | 启动后打开的页面 |
| `BROWSER_PROXY` | 空 | 传给 `--proxy-server` |
| `BROWSER_URL_ALLOWLIST` | 空 | 逗号分隔的 Chromium URL 模式；设置后只允许访问这些地址，例如 `example.com,*.example.com` |
| `BROWSER_EXTRA_ARGS` | 空 | 追加的 Chromium 启动参数 |
| `BROWSER_NO_SANDBOX` | `true` | 容器默认没有 user namespace，保持 `--no-sandbox` |
| `TZ` | `Asia/Shanghai` | 时区 |

数据都在 `/data`：`/data/profile` 是 Chromium profile，`/data/downloads` 是浏览器默认下载目录，`/data/uploads` 是文件上传默认目录，`/data/recordings` 是桌面录屏目录，`/data/states` 是状态快照目录。挂卷后 Cookie 和 localStorage 在容器重建后仍然保留；启动时会清掉 `Singleton*` 锁文件，避免换了主机名的 Pod 打不开旧 profile。

---

## 组件二：`aibrowser-manager`（持久化 Profile 与容器实例管理服务）

独立控制面服务（`manager/`），将**持久化 Profile 数据**与**浏览器容器实例**解耦，支持 `docker` 与 `kubernetes` 两种容器编排驱动：

- **Profile 独立持久化**：每个 Profile 存储在 `<DATA_DIR>/profiles/<profile_id>` 下。销毁浏览器容器实例不会删除 Profile；只有显式删除空闲 Profile 才清理磁盘数据。同一时刻一个 Profile 最多被一个运行中的容器实例挂载。
- **真实容器生命周期**：新建实例时真实拉起独立的 `aibrowser` Docker 容器或 Kubernetes Pod；删除实例时真实销毁容器释放 CPU/内存，随后可随时新建实例重新挂载原 Profile。
- **统一网关反代**：按 `instance_id` 或 `profile_id` 统一代理每个容器实例的 noVNC 远程接管桌面、CDP（HTTP + WebSocket）以及内置运行时 API（文件/录屏/状态），调用方无需直接感知底层 Pod IP 或单容器令牌。

### 核心 HTTP API（默认监听 `:8090`）

| 方法与路径 | 说明 |
| --- | --- |
| `GET /healthz`、`GET /readyz` | 健康检查 |
| `GET /v1/profiles` | 列出所有持久化 Profile 及当前挂载的实例 ID |
| `POST /v1/profiles` | 创建空持久化 Profile（`name`, `description`, `tags`） |
| `PATCH /v1/profiles/{profileID}` | 更新 Profile 名称、备注或标签 |
| `DELETE /v1/profiles/{profileID}` | 彻底删除未挂载的空闲 Profile 及其磁盘数据 |
| `GET /v1/instances` | 列出所有运行中的浏览器容器实例 |
| `POST /v1/instances` | 真实启动一个 `aibrowser` 容器实例（传 `profile_id` 挂载已有 Profile，或留空自动新建 Profile） |
| `GET /v1/instances/{instanceID}` | 获取单个容器实例状态与接入路径 |
| `DELETE /v1/instances/{instanceID}` | 销毁浏览器容器实例（保留 Profile 持久化数据） |
| `GET /v1/instances/{instanceID}/handoff/{token}` | 打开该实例的 noVNC 远程桌面接管页 |
| `GET /v1/instances/{instanceID}/novnc/{rest...}` | 实例 noVNC 静态资源与 WebSocket 代理 |
| `* /v1/instances/{instanceID}/cdp/{rest...}` | 按实例 ID 代理 CDP HTTP 与 WebSocket（如 Playwright `connectOverCDP("http://manager:8090/v1/instances/<id>/cdp")`） |
| `* /v1/profiles/{profileID}/cdp/{rest...}` | 按持久化 Profile ID 自动路由至当前挂载该 Profile 的运行中容器 CDP |
| `* /v1/instances/{instanceID}/api/{rest...}` | 按实例 ID 透传容器内 `/v1/*` 接口（如 `/api/file/list`、`/api/browser/state`） |
| `* /v1/profiles/{profileID}/api/{rest...}` | 按持久化 Profile ID 透传容器内 `/v1/*` 接口 |

### 管理服务环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `AIBROWSER_MANAGER_LISTEN_ADDR` | `:8090` | HTTP 监听地址 |
| `AIBROWSER_MANAGER_API_TOKEN` | 空 | 可选全局 API Bearer 令牌；为空时不校验控制面 Bearer（适合受 NetworkPolicy 保护的集群内网） |
| `AIBROWSER_MANAGER_DRIVER` | `docker` | 容器编排驱动：`docker` 或 `kubernetes` |
| `AIBROWSER_MANAGER_DATA_DIR` | `/data` | Profile 与元数据持久化目录 |
| `AIBROWSER_MANAGER_BROWSER_IMAGE` | `ghcr.io/k8scat/aibrowser:v0.3.0` | 启动实例使用的 `aibrowser` 镜像 |
| `AIBROWSER_MANAGER_MAX_INSTANCES` | `8` | 最大同时运行的浏览器容器实例数（`1..64`） |
| `AIBROWSER_MANAGER_SHM_SIZE` | `1Gi` | 浏览器容器 `/dev/shm` 共享内存大小 |
| `AIBROWSER_MANAGER_ADOPT_LEGACY` | `true` | 首次启动若 `profiles/` 为空且根目录存在遗留 Chromium profile 目录时，自动无损纳管 |
| `AIBROWSER_MANAGER_HOST_DATA_DIR` | 同 `DATA_DIR` | `docker` 驱动下宿主机侧对应的挂载路径 |
| `AIBROWSER_MANAGER_DOCKER_NETWORK` | 空 | `docker` 驱动下附加的容器网络名 |
| `AIBROWSER_MANAGER_DOCKER_HOST_PORT` | `true` | `docker` 驱动下是否映射 `127.0.0.1` 随机端口访问容器 |
| `AIBROWSER_MANAGER_K8S_NAMESPACE` | 自动读取 SA | `kubernetes` 驱动下创建浏览器 Pod 的命名空间 |
| `AIBROWSER_MANAGER_K8S_PVC_NAME` | 必填（K8s） | `kubernetes` 驱动下存储 Profile 的共享 PVC 名称 |
| `AIBROWSER_MANAGER_K8S_NODE_NAME` | 自动探测 | `kubernetes` 驱动下固定调度的节点名（RWO 云盘卷同节点挂载） |
| `AIBROWSER_MANAGER_K8S_POD_NAME` | 空 | 管理服务自身 Pod 名（未指定 `NODE_NAME` 时自动读取自身所在节点） |
| `AIBROWSER_MANAGER_K8S_IMAGE_PULL_SECRET` | 空 | `kubernetes` 驱动下浏览器 Pod 的 `imagePullSecrets` 名称 |
| `AIBROWSER_MANAGER_K8S_REQUEST_CPU` / `MEMORY` | `100m` / `256Mi` | `kubernetes` 驱动下单个浏览器 Pod 的资源请求 |
| `AIBROWSER_MANAGER_K8S_LIMIT_CPU` / `MEMORY` | `1500m` / `2Gi` | `kubernetes` 驱动下单个浏览器 Pod 的资源上限 |
| `AIBROWSER_MANAGER_K8S_POD_LABELS` | 空 | 附加到浏览器 Pod 的标签（`k1=v1,k2=v2`） |

---

## 测试与发布

```bash
make test-manager    # 运行 aibrowser-manager 单元测试
make smoke           # 构建运行时镜像并执行端到端冒烟测试
make smoke-manager   # 执行 aibrowser-manager 真实容器生命周期与 Profile 重挂载测试
```

推送 `vX.Y.Z` Git tag 后，GitHub Actions（`.github/workflows/image.yml`）自动构建并推送 `ghcr.io/k8scat/aibrowser` 与 `ghcr.io/k8scat/aibrowser-manager` 多架构镜像。

## 许可证

[MIT](./LICENSE)

## 已知限制

- 一个容器只有一个浏览器、一个 profile；多账号同时在线可由 `aibrowser-manager` 编排多个独立容器实例并分别挂载对应 Profile。
- 用的是 Debian 的 Chromium 包，版本跟随 Debian 安全更新，不能锁定具体版本；要锁版本可以换成 Playwright 的 Chromium 构建。
- 没有 WebRTC，人工接管通过 noVNC 传输画面，在高延迟网络下会有些卡顿。
- 单容器令牌是共享密钥，生产使用时应通过 `aibrowser-manager` 或上层服务签发接管链接，而不是把 `AIBROWSER_TOKEN` 直接暴露给终端浏览器。

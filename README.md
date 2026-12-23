# aibrowser

单容器、单个有界面 Chromium 的浏览器运行时。自动化程序通过 CDP 连接，人工通过浏览器里的 noVNC 接管，两边操作的是同一个浏览器、同一个 profile。

适合需要长期保持登录、偶尔要人工处理验证码或滑块的自动化场景：浏览器常驻在容器里，profile 落在卷上，自动化和人工随时切换。

预构建镜像：`ghcr.io/k8scat/aibrowser`（`linux/amd64`、`linux/arm64`，按 Git tag 发布）。

## 结构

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

## 构建与运行

```bash
# 使用预构建镜像
docker pull ghcr.io/k8scat/aibrowser:latest

# 或本地构建（国内可加 --build-arg APT_MIRROR=https://mirrors.tuna.tsinghua.edu.cn）
make build

export AIBROWSER_TOKEN=$(openssl rand -hex 16)
docker run -d --name aibrowser -p 127.0.0.1:8080:8080 --shm-size=1g \
  -e AIBROWSER_TOKEN=$AIBROWSER_TOKEN -v aibrowser-data:/data ghcr.io/k8scat/aibrowser:latest
```

也可以用 `docker compose up -d`（需先 export `AIBROWSER_TOKEN`）。

- 人工接管：浏览器打开 `http://127.0.0.1:8080/?token=$AIBROWSER_TOKEN`。
- 自动化（Playwright）：

```js
const browser = await chromium.connectOverCDP("http://127.0.0.1:8080", {
  headers: { Authorization: `Bearer ${process.env.AIBROWSER_TOKEN}` },
});
const context = browser.contexts()[0]; // 持久化 profile 的默认 context，不要 newContext()
```

`browser.close()` 只断开 CDP 连接，不会关掉容器里的浏览器。

## HTTP 接口

所有 `/v1/*` 接口均通过 `8080` 端口对外提供，鉴权方式与 CDP 一致（`Authorization: Bearer $AIBROWSER_TOKEN`、Cookie `aibrowser_token` 或 `?token=`）。所有文件类路径均限定在 `/data` 下，且禁止通过文件接口直接读写 `/data/profile`。

### 文件上传、下载与列表

- `POST /v1/file/upload`：支持 `multipart/form-data`（字段 `file` 与可选 `path`，默认保存到 `/data/uploads/<文件名>`）、`application/octet-stream`（配合 `?path=`）以及 JSON（`path`、`content`、`encoding: "utf-8" | "base64"`）。
- `GET /v1/file/list?path=/data/downloads`（或 `POST /v1/file/list`）：列出目录内容，默认列出 `/data/downloads`。
- `GET /v1/file/download?path=/data/downloads/report.pdf`：下载文件流（支持 `HEAD` 与 `Range` 分片请求）。
- `POST /v1/file/delete`（或 `DELETE /v1/file/delete?path=…`）：删除指定文件。

```bash
# 上传文件供网页选择上传
curl -H "Authorization: Bearer $AIBROWSER_TOKEN" \
  -F "file=@./sample.pdf" \
  http://127.0.0.1:8080/v1/file/upload

# 查看并取回浏览器下载产物
curl -H "Authorization: Bearer $AIBROWSER_TOKEN" \
  "http://127.0.0.1:8080/v1/file/list?path=downloads"
curl -L -H "Authorization: Bearer $AIBROWSER_TOKEN" \
  "http://127.0.0.1:8080/v1/file/download?path=downloads/report.pdf" -o report.pdf
```

### 桌面录屏

- `POST /v1/display/record`：基于 `ffmpeg` 录制整个 X11 桌面并输出 H.264 MP4，`action` 支持 `start`、`status`、`stop`；`start` 可选参数：`save_path`（默认 `/data/recordings/recording_<时间戳>.mp4`）、`fps`（1–30，默认 `10`）、`crf`（0–51，默认 `28`）、`max_duration`（秒，上限受 `AIBROWSER_RECORD_MAX_DURATION` 控制）。
- `GET /v1/display/recordings`：列出 `/data/recordings` 下的录屏文件，停止后可通过 `/v1/file/download` 下载。

```bash
curl -X POST http://127.0.0.1:8080/v1/display/record \
  -H "Authorization: Bearer $AIBROWSER_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"action":"start","fps":10}'

curl -X POST http://127.0.0.1:8080/v1/display/record \
  -H "Authorization: Bearer $AIBROWSER_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"action":"stop"}'
```

### 浏览器状态导入导出与 Cookies

状态 JSON 格式与 Playwright `storageState`（`{ "cookies": [...], "origins": [{ "origin": "...", "localStorage": [...] }] }`）完全兼容：

- `GET /v1/browser/state`：导出当前浏览器的全部 Cookies 与已存储域名的 `localStorage`。
- `POST /v1/browser/state/save`：导出状态；传入 `{"path": "states/account.json"}` 时写入 `/data/states/account.json`，不传 `path` 时直接在响应中返回 `state`。
- `POST /v1/browser/state/load`：从 `{"path": "states/account.json"}` 或内联 `{"state": {...}}` 恢复 Cookies 与 `localStorage`（`clear_existing` 默认为 `true`，设为 `false` 可增量合并）。
- `GET /v1/browser/cookies`（可选 `?urls=` 过滤）、`POST /v1/browser/cookies`、`DELETE /v1/browser/cookies`（传 `name` 精确删除单个 Cookie，不传则清空全部 Cookies）。

## 环境变量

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

## 测试

```bash
make smoke   # 构建镜像 → 启动容器 → 跑冒烟 → 重建容器验证持久化 → 清理
```

或者对已在运行的实例手动跑：

```bash
cd test && npm ci
AIBROWSER_URL=http://127.0.0.1:8080 AIBROWSER_TOKEN=$AIBROWSER_TOKEN node smoke.mjs
# 重建容器后再跑一次，验证 profile 持久化：
AIBROWSER_EXPECT_COOKIE=1 AIBROWSER_URL=http://127.0.0.1:8080 AIBROWSER_TOKEN=$AIBROWSER_TOKEN node smoke.mjs
```

## 发布

镜像版本通过 Git tag（`vX.Y.Z`）管理，推送 tag 后触发 GitHub Actions（`.github/workflows/image.yml`）构建 `linux/amd64` 与 `linux/arm64` 多架构镜像并推送到 `ghcr.io/k8scat/aibrowser`：

```bash
git tag v0.1.0
git push origin v0.1.0
```

生成的镜像标签示例（以 `v0.1.0` 为例）：`v0.1.0`、`0.1.0`、`v0.1`、`0.1`、`latest`（带 `-rc` / `-beta` 等预发布后缀的 tag 不会覆盖 `latest`）。发布流水线不捆绑回归测试，发版前在本地单独执行 `make smoke`。

## 许可证

[MIT](./LICENSE)

## 已知限制

- 一个容器只有一个浏览器、一个 profile；可通过 `/v1/browser/state/*` 导入导出状态来迁移或串行切换会话，但多账号同时在线仍需起多个容器（K8s 里一个账号一个 StatefulSet 副本或一个 Pod）。
- 用的是 Debian 的 Chromium 包，版本跟随 Debian 安全更新，不能锁定具体版本；要锁版本可以换成 Playwright 的 Chromium 构建。
- 没有 WebRTC，人工接管通过 noVNC 传输画面，在高延迟网络下会有些卡顿。
- 令牌是单个共享密钥，生产使用时应该由上层服务签发一次性的接管链接，而不是把 `AIBROWSER_TOKEN` 直接给用户。

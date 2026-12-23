# AGENTS.md

## 项目

aibrowser：有界面 Chromium 容器运行时与实例管理套件。

- `aibrowser`（根目录）：单容器有界面 Chromium 运行时，CDP 给自动化，noVNC 给人工接管，nginx 在 8080 统一鉴权。
- `aibrowser-manager`（`manager/`）：独立的浏览器容器编排与持久化 Profile 控制面服务（支持 Docker / Kubernetes 驱动），统一提供 Profile 管理、容器实例起停重挂载、noVNC 远程接管网关与 CDP 代理网关。

## 目录

- `Dockerfile`：运行时镜像，基于 `debian:trixie-slim`，只装系统包，不在镜像里放业务代码。
- `rootfs/`：原样拷进运行时镜像根目录。`etc/aibrowser/` 放 supervisord 和 nginx 模板，`usr/local/bin/aibrowser-*` 放启动脚本。
- `manager/`：控制面服务 Go 模块与独立 `manager/Dockerfile`。
- `test/smoke.mjs`：运行时冒烟测试（playwright-core + ws），`make smoke` 跑完整流程。

## 约定

- 本仓库为完全通用的开源项目，严禁写入任何外部私有业务名称、域名或专有业务逻辑。
- 所有容器进程默认以非 root（uid 1000）运行。
- 构建与发布流水线（Dockerfile / GitHub Actions）不自动捆绑回归测试套件；改动后在构建外单独运行 `make test-manager` 或 `make smoke` 验证。
- 环境变量：运行时开关用 `BROWSER_*`，运行时鉴权用 `AIBROWSER_*`，控制面配置用 `AIBROWSER_MANAGER_*`。
- 文档、注释、提交说明用中文。

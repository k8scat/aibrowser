# AGENTS.md

## 项目

aibrowser：单容器有界面 Chromium 运行时，CDP 给自动化，noVNC 给人工接管，nginx 在 8080 统一鉴权。

## 目录

- `Dockerfile`：基于 `debian:trixie-slim`，只装系统包，不在镜像里放业务代码。
- `rootfs/`：原样拷进镜像根目录。`etc/aibrowser/` 放 supervisord 和 nginx 模板，`usr/local/bin/aibrowser-*` 放启动脚本。
- `test/smoke.mjs`：冒烟测试（playwright-core + ws），`make smoke` 跑完整流程。

## 约定

- 所有进程以 uid 1000 运行；只有 8080 对外，其余端口只监听 127.0.0.1。
- 新增对外路径必须经过 nginx 鉴权（`$ab_authorized`），`/healthz` 除外。
- 改 nginx、supervisord 或启动脚本后必须跑 `make smoke`，全部 PASS 再提交。
- 环境变量：运行时开关用 `BROWSER_*`，项目自身配置用 `AIBROWSER_*`；新增变量同步更新 README 的环境变量表和 Dockerfile 的 ENV 默认值。
- 文档、注释、提交说明用中文。

# check=skip=SecretsUsedInArgOrEnv
# aibrowser：单容器、单个有界面 Chromium，供自动化（CDP）和人工接管（noVNC）共用。
# 进程：Xvnc(:99) + openbox + chromium + aibrowser-api + websockify + nginx，由 supervisord 管理，全部以非 root 运行。
# 对外只暴露 8080；9222(CDP)、18080(API)、5900(VNC)、6080(websockify) 只监听 127.0.0.1。
FROM debian:trixie-slim

ARG DEBIAN_FRONTEND=noninteractive
ARG APT_MIRROR=

RUN set -eux; \
    if [ -n "${APT_MIRROR}" ]; then \
      boot_mirror="$(printf '%s' "${APT_MIRROR}" | sed 's#^https://#http://#')"; \
      sed -i "s#http://deb.debian.org#${boot_mirror}#g" /etc/apt/sources.list.d/debian.sources; \
    fi; \
    apt-get update; \
    apt-get install -y --no-install-recommends \
      ca-certificates curl tini tzdata procps \
      chromium ffmpeg \
      tigervnc-standalone-server openbox \
      novnc python3-websockify \
      nginx supervisor \
      fonts-noto-cjk fonts-noto-color-emoji fonts-liberation; \
    if [ -n "${APT_MIRROR}" ]; then \
      sed -i "s#${boot_mirror}#${APT_MIRROR}#g" /etc/apt/sources.list.d/debian.sources; \
    fi; \
    rm -rf /var/lib/apt/lists/*; \
    groupadd -g 1000 browser; \
    useradd -m -u 1000 -g 1000 -s /bin/bash browser; \
    mkdir -p /data /etc/chromium/policies/managed; \
    mkdir -p /tmp/.X11-unix && chmod 1777 /tmp/.X11-unix; \
    chown -R browser:browser /data /etc/chromium/policies/managed; \
    # nginx 以非 root 运行，默认目录改到 /tmp
    rm -f /etc/nginx/sites-enabled/default

COPY rootfs/ /
RUN chmod 0755 /usr/local/bin/aibrowser-*

ENV DISPLAY=:99 \
    TZ=Asia/Shanghai \
    LANG=C.UTF-8 \
    SCREEN_WIDTH=1440 \
    SCREEN_HEIGHT=900 \
    BROWSER_LANG=zh-CN \
    BROWSER_NO_SANDBOX=true \
    BROWSER_START_URL=about:blank \
    BROWSER_PROXY= \
    BROWSER_URL_ALLOWLIST= \
    BROWSER_EXTRA_ARGS= \
    AIBROWSER_TOKEN= \
    AIBROWSER_AUTH_DISABLED=false \
    AIBROWSER_MAX_UPLOAD_SIZE=100m \
    AIBROWSER_RECORD_MAX_DURATION=600

LABEL org.opencontainers.image.source="https://github.com/k8scat/aibrowser" \
      org.opencontainers.image.description="Headful Chromium container runtime with CDP, noVNC handoff, and token auth" \
      org.opencontainers.image.licenses="MIT"

USER browser
WORKDIR /home/browser
VOLUME ["/data"]
EXPOSE 8080
HEALTHCHECK --interval=15s --timeout=5s --start-period=20s --retries=3 CMD ["/usr/local/bin/aibrowser-healthcheck"]
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/aibrowser-entrypoint"]

# aibrowser-manager：轻量浏览器容器实例与持久化 Profile 控制面服务
# 注意：遵循构建流水线不自动捆绑回归测试套件的约定，单测请在构建外单独执行。
FROM golang:1.24-alpine AS builder

WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/

ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/aibrowser-manager ./cmd/aibrowser-manager

FROM alpine:3.21
ARG APT_MIRROR=
RUN apk add --no-cache ca-certificates tzdata docker-cli \
    && addgroup -g 1000 manager \
    && adduser -D -u 1000 -G manager manager \
    && mkdir -p /data \
    && chown -R manager:manager /data

COPY --from=builder /out/aibrowser-manager /usr/local/bin/aibrowser-manager

ENV TZ=Asia/Shanghai \
    AIBROWSER_MANAGER_LISTEN_ADDR=:8090 \
    AIBROWSER_MANAGER_DATA_DIR=/data \
    AIBROWSER_MANAGER_DRIVER=docker

LABEL org.opencontainers.image.source="https://github.com/k8scat/aibrowser" \
      org.opencontainers.image.description="Control plane for aibrowser container instances and persistent profiles" \
      org.opencontainers.image.licenses="MIT"

USER 1000:1000
WORKDIR /home/manager
VOLUME ["/data"]
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/aibrowser-manager"]

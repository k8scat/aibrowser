IMAGE ?= aibrowser:dev
MANAGER_IMAGE ?= aibrowser-manager:dev
PORT ?= 28480
NAME ?= aibrowser-smoke
APT_MIRROR ?=

.PHONY: build build-manager test-manager smoke smoke-manager clean

build:
	docker build --build-arg APT_MIRROR=$(APT_MIRROR) -t $(IMAGE) .

build-manager:
	docker build -t $(MANAGER_IMAGE) ./manager

test-manager:
	cd manager && go test -v ./...

smoke-manager:
	@set -e; \
	mkdir -p "$$HOME/.cache"; \
	dir=$$(mktemp -d "$$HOME/.cache/aibrowser-manager-smoke.XXXXXX"); \
	tok=$$(openssl rand -hex 16); \
	cleanup() { \
	  [ -n "$$pid" ] && kill $$pid >/dev/null 2>&1 || true; \
	  ids=$$(docker ps -aq --filter "label=aibrowser.managed=true"); \
	  [ -n "$$ids" ] && docker rm -f $$ids >/dev/null 2>&1 || true; \
	  rm -rf "$$dir"; \
	}; \
	trap cleanup EXIT; \
	(cd manager && AIBROWSER_MANAGER_LISTEN_ADDR=127.0.0.1:28090 \
	  AIBROWSER_MANAGER_API_TOKEN=$$tok \
	  AIBROWSER_MANAGER_DRIVER=docker \
	  AIBROWSER_MANAGER_DATA_DIR=$$dir \
	  AIBROWSER_MANAGER_BROWSER_IMAGE=$(IMAGE) \
	  go run ./cmd/aibrowser-manager) >"$$dir/manager.log" 2>&1 & \
	pid=$$!; \
	for i in $$(seq 1 30); do \
	  curl -fsS -o /dev/null http://127.0.0.1:28090/healthz 2>/dev/null && break; sleep 0.5; \
	done; \
	(cd test && npm ci --no-audit --no-fund >/dev/null); \
	AIBROWSER_MANAGER_URL=http://127.0.0.1:28090 AIBROWSER_MANAGER_API_TOKEN=$$tok node test/smoke-manager.mjs

# 构建 → 启动 → 冒烟 → 重建容器验证 profile 持久化 → 清理
smoke: build
	@set -e; \
	token=$$(openssl rand -hex 16); \
	cleanup() { docker rm -f $(NAME) >/dev/null 2>&1 || true; docker volume rm $(NAME)-data >/dev/null 2>&1 || true; }; \
	trap cleanup EXIT; cleanup; \
	start() { \
	  docker run -d --name $(NAME) -p 127.0.0.1:$(PORT):8080 --shm-size=1g \
	    -e AIBROWSER_TOKEN=$$token -v $(NAME)-data:/data $(IMAGE) >/dev/null; \
	  for i in $$(seq 1 60); do \
	    [ "$$(docker inspect -f '{{.State.Health.Status}}' $(NAME))" = healthy ] && return 0; sleep 1; \
	  done; docker logs $(NAME); return 1; \
	}; \
	echo "== 无令牌应拒绝启动"; \
	if docker run --rm $(IMAGE) true >/dev/null 2>&1; then echo "FAIL: 无令牌也启动了"; exit 1; fi; \
	(cd test && npm ci --no-audit --no-fund >/dev/null); \
	echo "== 第一次启动"; start; \
	AIBROWSER_URL=http://127.0.0.1:$(PORT) AIBROWSER_TOKEN=$$token node test/smoke.mjs; \
	echo "== Chromium 崩溃自愈"; \
	docker exec $(NAME) pkill -KILL -f '^/usr/lib/chromium/chromium'; sleep 8; \
	curl -fsS -o /dev/null http://127.0.0.1:$(PORT)/healthz && echo "PASS  崩溃后自动拉起"; \
	echo "== 重建容器验证持久化"; \
	docker stop -t 20 $(NAME) >/dev/null; docker rm $(NAME) >/dev/null; start; \
	AIBROWSER_EXPECT_COOKIE=1 AIBROWSER_URL=http://127.0.0.1:$(PORT) AIBROWSER_TOKEN=$$token node test/smoke.mjs

clean:
	-docker rm -f $(NAME)
	-docker volume rm $(NAME)-data

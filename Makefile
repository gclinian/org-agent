SHELL := /bin/bash
.DEFAULT_GOAL := help

VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
IMAGE    ?= org-agent:$(VERSION)
# BASE_URL 留空時，mockcli 會自己從 .env 的 HTTP_ADDR 推得位址（預設 http://localhost:8080）。
BASE_URL ?=
MOCKCLI  := go run ./cmd/mockcli $(if $(BASE_URL),-url $(BASE_URL))
TEST_PG_PORT ?= 55433
TEST_DATABASE_URL ?= postgres://postgres:test@localhost:$(TEST_PG_PORT)/postgres?sslmode=disable

.PHONY: help
help: ## 顯示所有指令
	@grep -E '^[a-zA-Z0-9_-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*## "}{printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

# ---- 開發 -------------------------------------------------------------------
.PHONY: build
build: ## 編譯 server 與 mockcli 到 ./bin
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o bin/org-agent ./cmd/server
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/mockcli ./cmd/mockcli

.PHONY: run
run: ## 本機執行（讀取 .env；需要可連線的 PostgreSQL，可先 make db-up）
	go run ./cmd/server

.PHONY: run-offline
run-offline: ## 零依賴執行：記憶體儲存 + 規則式假 LLM（免資料庫、免金鑰、免 LINE；.env 已填金鑰、有讀不懂的行或設定值有誤也能啟動，只有命令列或環境變數指定對外的 HTTP_ADDR 而 token 用不上時會停下）
	@# ORG_AGENT_DOTENV=optional：這是現場的備案，不能被它用不到的設定擋住。.env 讀不懂或設定值無效時會印出警告並略過，
	@# 而且沒有另外指定 HTTP_ADDR 時只綁本機（沒有 token 的 mock channel 可以冒充任何員工）。
	APP_ENV=development STORAGE_DRIVER=memory LLM_PROVIDER=mock LOG_FORMAT=text \
	LINE_CHANNEL_SECRET= LINE_CHANNEL_ACCESS_TOKEN= MOCK_CHANNEL_ENABLED=true \
	ORG_AGENT_DOTENV=optional \
	go run ./cmd/server

.PHONY: preflight
preflight: ## Demo 前自我檢查：資料庫、LLM 工具呼叫、語音轉文字、LINE 金鑰與綁定（讀取 .env，會實際呼叫各服務）
	go run ./cmd/server preflight

.PHONY: fmt
fmt: ## gofmt
	gofmt -w cmd internal migrations

.PHONY: lint
lint: ## gofmt 檢查 + go vet
	@test -z "$$(gofmt -l cmd internal migrations)" || (echo "gofmt needed:"; gofmt -l cmd internal migrations; exit 1)
	go vet ./...

.PHONY: tidy
tidy: ## go mod tidy
	go mod tidy

# ---- 測試 -------------------------------------------------------------------
.PHONY: test
test: ## 單元測試 + 整合測試（記憶體後端，不需資料庫）
	go test -race -count=1 ./...

.PHONY: test-integration
test-integration: ## 以真實 PostgreSQL 16 重跑全部測試（自動啟動並清除暫時容器）
	@docker rm -f org-agent-test-pg >/dev/null 2>&1 || true
	docker run -d --name org-agent-test-pg -e POSTGRES_PASSWORD=test -p 127.0.0.1:$(TEST_PG_PORT):5432 postgres:16-alpine >/dev/null
	@echo "waiting for PostgreSQL..."; \
	for i in $$(seq 1 60); do docker exec org-agent-test-pg pg_isready -U postgres >/dev/null 2>&1 && break; sleep 1; done; sleep 1
	TEST_DATABASE_URL='$(TEST_DATABASE_URL)' go test -race -count=1 ./... ; status=$$? ; \
	docker rm -f org-agent-test-pg >/dev/null ; exit $$status

.PHONY: test-dotenv-parity
test-dotenv-parity: ## 用本機的 docker compose 對照 .env 讀法（確認 make run 與 docker compose 讀到的值相同）
	ORG_AGENT_COMPOSE_PARITY=1 go test -count=1 -run TestDotEnvAgainstDockerCompose -v ./internal/config/

.PHONY: cover
cover: ## 產生覆蓋率報告 coverage.html
	go test -race -count=1 -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out -o coverage.html
	@go tool cover -func=coverage.out | tail -1

# ---- Docker -----------------------------------------------------------------
.PHONY: docker-build
docker-build: ## 建置映像檔
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

.PHONY: up
up: ## docker compose up --build（背景執行，等到 app 通過健康檢查）
	@# --wait：等 app 的健康檢查通過才算成功；設定有誤而不斷重啟時會在這裡失敗，不會印出連不上的網址。
	@docker compose up --build -d --wait --wait-timeout 180 || { \
		echo "⚠ app 沒有通過健康檢查（可能是設定有誤而啟動失敗）：請執行 docker compose ps 與 make logs 查看原因"; exit 1; }
	@# 對外的埠由 APP_PORT 決定（環境變數優先，其次是 .env，預設 8080）；直接問 compose 實際發佈在哪個埠。
	@addr="$$(docker compose port app 8080 2>/dev/null | tail -1)"; \
	port="$${addr##*:}"; port="$${port:-8080}"; \
	echo "→ http://localhost:$$port/readyz"; \
	if [ "$$port" != "8080" ]; then echo "  APP_PORT=$$port：make demo / make chat-* 請加上 BASE_URL=http://localhost:$$port"; fi

.PHONY: down
down: ## 停止並移除容器（保留資料）
	docker compose down

.PHONY: reset
reset: ## 停止並清除所有資料
	docker compose down -v

.PHONY: logs
logs: ## 追蹤 app 日誌
	docker compose logs -f app

.PHONY: db-up
db-up: ## 只啟動 PostgreSQL（搭配 make run）
	docker compose up -d postgres

.PHONY: psql
psql: ## 進入資料庫
	docker compose exec postgres psql -U orgagent -d orgagent

# ---- 免 LINE 測試 -----------------------------------------------------------
.PHONY: demo
demo: ## 對執行中的服務自動跑完整 Demo 劇本（派工→草擬→退回→重擬→核准→回報）
	$(MOCKCLI) demo

.PHONY: chat-boss
chat-boss: ## 以老闆身分互動（mock channel）
	$(MOCKCLI) chat -as mock-boss

.PHONY: chat-staff
chat-staff: ## 以小明身分互動（mock channel）
	$(MOCKCLI) chat -as mock-xiaoming

.PHONY: clean
clean: ## 清除建置產物
	rm -rf bin dist coverage.out coverage.html

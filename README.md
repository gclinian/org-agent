# org-agent — Enterprise Agent System

每位員工都有一個專屬 AI 助理（Agent），主管用聊天軟體下指令就能交辦工作：
助理查資料、擬草稿，**承辦人核准後才執行**，最後自動向主管結案回報。

- **語言／執行環境**：Go 1.26、`net/http`、`log/slog`（JSON）、PostgreSQL 16（`pgx/v5`）
- **架構**：Hexagonal（Ports & Adapters）——核心完全不認識 LINE、PostgreSQL 或任何 LLM 廠商
- **雲原生**：完全無狀態、`/healthz`、`/readyz`、Graceful Shutdown、distroless non-root 映像檔、K8s manifests
- **首發通路**：LINE（文字 + 語音 + Flex Message 審批卡片）；另附 mock channel 供自動化測試與本機 CLI

> 沒有 LINE 帳號、沒有 LLM 金鑰、沒有資料庫也能跑完整流程：見 [30 秒體驗](#30-秒體驗零依賴)。

---

## 目錄

1. [30 秒體驗（零依賴）](#30-秒體驗零依賴)
2. [Demo 劇本](#demo-劇本)
3. [架構](#架構)
4. [任務狀態機與可靠性設計](#任務狀態機與可靠性設計)
5. [用 Docker Compose 啟動](#用-docker-compose-啟動)
6. [LINE 現場 Demo（ngrok / cloudflared）](#line-現場-demongrok--cloudflared)
7. [免 LINE 本機測試（CLI 與 curl）](#免-line-本機測試cli-與-curl)
8. [環境變數](#環境變數)
9. [測試](#測試)
10. [部署到 Kubernetes](#部署到-kubernetes)
11. [擴充指南：Slack / Teams、MCP、NATS / Kafka、真實 CRM](#擴充指南)
12. [已知限制與尚未驗證的部分](#已知限制與尚未驗證的部分)
13. [疑難排解](#疑難排解)

---

## 30 秒體驗（零依賴）

只需要 Go（1.23 以上即可，會自動下載 `go.mod` 指定的 toolchain）：

```bash
# 終端機 A：記憶體儲存 + 離線規則式假 LLM，免資料庫、免金鑰、免 LINE
make run-offline

# 終端機 B：自動跑完整劇本（派工 → 查資料 → 審批卡片 → 退回 → 重擬 → 核准 → 回報）
make demo
```

`make demo` 會以內建的 mock 帳號扮演老闆與小明，逐步印出雙方在聊天視窗看到的內容。
想自己操作可以開兩個終端機分別執行 `make chat-boss` 與 `make chat-staff`。

> 離線模式的「LLM」是一個規則式的假模型（`internal/adapters/llm/mockllm`），只看得懂 Demo 劇本這類句型，
> 用途是讓流程在沒有金鑰時也能完整展示。正式 Demo 請接上真實模型（見下文）。

---

## Demo 劇本

```mermaid
sequenceDiagram
    autonumber
    actor Boss as 老闆（林志豪）
    participant CH as Channel Adapter<br/>（LINE / mock）
    participant ORC as Orchestrator
    participant SUP as SupervisorAgent
    participant DB as PostgreSQL
    participant BUS as EventBus
    participant EMP as EmployeeAgent
    participant TOOLS as Tools<br/>（CRM / Calendar）
    actor Staff as 小明（王小明）

    Boss->>CH: 文字或語音：「幫我叫小明查一下大安科技上季的報價，<br/>順便約下週三下午跟他們開檢討會。」
    CH->>ORC: IncomingEvent（驗簽、語音轉文字、統一格式）
    ORC->>DB: 以身分對應表找出員工 → boss
    ORC->>SUP: Plan（意圖解析、找出下屬小明）
    ORC->>DB: 建立任務（DISPATCHED）
    ORC-->>Boss: 「已交辦給王小明的助理處理」
    ORC->>BUS: task.advance
    BUS->>ORC: 非同步取出
    ORC->>DB: Claim（IN_PROGRESS + 租約）
    ORC->>EMP: Draft
    EMP->>TOOLS: crm_search_quotes（大安科技・上季）
    EMP->>TOOLS: calendar_find_free_slots（下週三下午）
    EMP-->>ORC: 草稿 + 待執行動作（建立會議）
    ORC->>DB: WAITING_APPROVAL（草稿寫入 DB）
    ORC-->>Staff: ApprovalCard（LINE 上是 Flex Message）
    alt 退回修改
        Staff->>ORC: 點「退回修改」→ 輸入「改成下週四早上」
        ORC->>DB: REVISION_REQUESTED → REVISING
        ORC->>EMP: 依回饋重擬（第 2 版）
        ORC-->>Staff: 新的 ApprovalCard
    end
    Staff->>ORC: 點「核准並回報老闆」
    ORC->>DB: WAITING_APPROVAL → APPROVED（compare-and-swap，重複點擊在此被擋下）
    ORC->>TOOLS: calendar_create_meeting（冪等鍵 task:revision:action）
    ORC->>DB: COMPLETED
    ORC-->>Staff: 「已結案」通知
    ORC-->>Boss: 結構化結案回報（TaskReport）
```

內建示範資料（每次啟動會以「今天」為基準重新產生，所以「上季」「下週三」永遠查得到東西）：

| 類別 | 內容 |
| --- | --- |
| 組織 | 林志豪（總經理，老闆）、王小明（別名「小明」）、陳小華、張美玲（財務經理）、李志傑 |
| Mock CRM | 5 筆報價：大安科技 ×2（上季，合計 NT$1,449,000）、宏遠電子、聯合精密、北辰生醫 |
| Mock 行事曆 | 小明本週與下週共 14 筆行程；下週三下午第一個空檔是 14:00，下週四早上是 10:00 |

---

## 架構

### 依賴方向

```mermaid
flowchart LR
    subgraph Inbound["Inbound adapters"]
        HTTP["httpapi<br/>POST /webhooks/{channel}<br/>GET /healthz /readyz"]
    end

    subgraph Channels["Channel adapters"]
        LINE["channel/line<br/>驗簽・語音下載・Flex"]
        MOCK["channel/mock<br/>測試與 CLI"]
        NEXT["channel/slack、teams …<br/>（未來）"]
    end

    subgraph Core["核心（只依賴標準函式庫）"]
        direction TB
        SVC["service.Orchestrator<br/>狀態機・審批・冪等・跨通路路由"]
        AG["agent<br/>SupervisorAgent・EmployeeAgent"]
        PORTS["ports<br/>ChannelAdapter・ChannelRegistry・LLMProvider<br/>Tool・TaskRepository・EventBus …"]
        DOM["domain<br/>Employee・Identity・Task・IncomingEvent<br/>OutboundMessage・ApprovalCard"]
        SVC --> AG --> PORTS --> DOM
        SVC --> PORTS
    end

    subgraph Outbound["Outbound adapters"]
        LLM["llm<br/>OpenAI 相容 Chat + STT"]
        TOOLS["tools<br/>ToolRegistry・CRM・Calendar・MCP 擴充點"]
        PG["storage/postgres<br/>pgx・embed 遷移・種子資料"]
        BUS["bus<br/>in-process worker pool"]
    end

    HTTP --> SVC
    HTTP -. "以 {channel} 查 Registry" .-> Channels
    Channels -. implements .-> PORTS
    LLM -. implements .-> PORTS
    TOOLS -. implements .-> PORTS
    PG -. implements .-> PORTS
    BUS -. implements .-> PORTS
```

**鐵律**：`internal/domain`、`internal/ports`、`internal/agent`、`internal/service` 不 import 任何 adapter、LINE SDK 或 `pgx`。
可以用一行指令機械式驗證（應該沒有任何輸出）：

```bash
go list -deps ./internal/domain ./internal/ports ./internal/agent ./internal/service \
  | grep -E 'line-bot-sdk|jackc/pgx|org-agent/internal/adapters'
```

所有實作只在 `internal/app/app.go`（composition root）組裝一次。

### 目錄

```text
org-agent/
├── cmd/
│   ├── server/main.go          # 進入點：設定、slog、訊號處理、graceful shutdown；另有 healthcheck / version 子指令
│   └── mockcli/                # 免 LINE 的本機測試 CLI（demo / chat / send / approve / reject / outbox）
├── internal/
│   ├── config/                 # 環境變數 → 型別化設定（集中驗證、機敏值遮罩）
│   ├── domain/                 # 核心模型：Employee, Identity, Task, IncomingEvent(=UnifiedEvent), OutboundMessage, ApprovalCard
│   ├── ports/                  # 介面：ChannelAdapter, ChannelRegistry, LLMProvider, Tool, TaskRepository, EventBus …
│   ├── agent/
│   │   ├── supervisor.go       # 主管端：意圖解析、找下屬、產生派工計畫、結案報告
│   │   └── employee.go         # 員工端：工具呼叫迴圈、草稿、依回饋重擬（只拿得到唯讀工具）
│   ├── service/
│   │   └── orchestrator.go     # 狀態機、審批流程、冪等、跨通路路由、對帳（reconciler）
│   ├── adapters/
│   │   ├── channel/
│   │   │   ├── registry.go     # ChannelRegistry
│   │   │   ├── line/           # Webhook 驗簽、語音下載與轉寫、ApprovalCard → Flex Message
│   │   │   └── mock/           # 模擬通路（自動化測試 + mockcli）
│   │   ├── httpapi/            # 通用路由 POST /webhooks/{channel}、/healthz、/readyz、中介層
│   │   ├── llm/                # OpenAI 相容 HTTP client（tool calling + STT）；mockllm/ 為離線假模型
│   │   ├── tools/              # ToolRegistry、Mock CRM / Calendar 工具、MCP 擴充點（ToolProvider）
│   │   ├── storage/
│   │   │   ├── postgres/       # pgx 實作、遷移執行器、種子資料
│   │   │   ├── memory/         # 記憶體實作（測試與離線模式）
│   │   │   ├── demodata/       # 示範資料（Go 版，與 SQL 種子等價）
│   │   │   └── storagetest/    # 兩種儲存實作共用的一致性測試
│   │   └── bus/                # EventBus：in-process 分區 worker pool（可替換為 NATS / Kafka）
│   └── app/                    # composition root + 端到端整合測試（e2e_test.go）
├── migrations/                 # 0001_init.sql、0002_seed_org.sql、R__demo_data.sql（embed.FS，啟動時自動執行）
├── deploy/k8s/                 # Deployment / Service / Ingress / HPA / PDB / ConfigMap / Secret 範例
├── Dockerfile                  # 多階段建置 → distroless static、nonroot
├── docker-compose.yml          # app + postgres（皆有 healthcheck）
├── .env.example
├── Makefile
└── README.md
```

### 核心介面

```go
// internal/ports/channel.go —— 新增通路只需要實作這三個方法
type ChannelAdapter interface {
    Type() domain.ChannelType
    // 驗簽、語音轉文字、把平台事件轉成統一的 IncomingEvent
    ParseWebhook(r *http.Request) ([]domain.IncomingEvent, error)
    // 純文字、ApprovalCard、TaskReport；怎麼畫由 adapter 決定（LINE → Flex Message）
    SendMessage(ctx context.Context, recipientExternalID string, msg domain.OutboundMessage) error
}

type ChannelRegistry interface {
    Register(adapter ChannelAdapter) error
    Get(channel domain.ChannelType) (ChannelAdapter, bool)
    Types() []domain.ChannelType
}
```

| Port | 職責 | 目前的 adapter |
| --- | --- | --- |
| `ChannelAdapter` / `ChannelRegistry` | 進出聊天平台 | `channel/line`、`channel/mock` |
| `LLMProvider`（含 `Transcriber`） | Chat completion + tool calling、語音轉文字 | `llm`（OpenAI 相容）、`llm/mockllm` |
| `Tool` / `ToolRegistry` / `ToolProvider` | Agent 可呼叫的能力；`ToolProvider` 是 MCP 擴充點 | `tools`（CRM、Calendar） |
| `TaskRepository` / `EmployeeRepository` / `EventInbox` | 任務、稽核事件、員工與身分、Webhook 去重 | `storage/postgres`、`storage/memory` |
| `CRMGateway` / `CalendarGateway` | 業務系統 | `storage/postgres`（mock 資料表）、`storage/memory` |
| `EventBus` | 非同步派送（at-least-once、同 key 有序） | `bus`（in-process） |

**身分與通路分離**：員工（`employees`）與聊天帳號（`employee_identities(employee_id, channel_type, external_user_id)`）是兩張表。
同一位員工可以同時綁 LINE、Slack、Teams；Orchestrator 發訊息時才依身分表決定走哪個通路。

---

## 任務狀態機與可靠性設計

```mermaid
stateDiagram-v2
    [*] --> DISPATCHED: 老闆交辦（先落地再回覆）
    DISPATCHED --> IN_PROGRESS: Claim（取得租約）
    IN_PROGRESS --> WAITING_APPROVAL: 草稿完成，送出審批卡片
    WAITING_APPROVAL --> APPROVED: 核准
    APPROVED --> COMPLETED: 執行待辦動作（建立會議）並回報
    WAITING_APPROVAL --> REVISION_REQUESTED: 退回修改
    REVISION_REQUESTED --> REVISING: 收到修改意見
    REVISING --> IN_PROGRESS: Claim（重擬，revision + 1）
    IN_PROGRESS --> FAILED: 重試次數用盡
    APPROVED --> FAILED: 執行多次失敗
    COMPLETED --> [*]
    FAILED --> [*]
```

| 風險 | 作法 |
| --- | --- |
| 重複點擊「核准」／兩個副本同時處理 | 所有狀態轉移都是 SQL **compare-and-swap**（`WHERE status = $from AND revision = $rev`）；輸的一方收到 `ErrConflict`，回覆「已經核准過了」而不重做 |
| 點了舊卡片 | 按鈕資料帶 `task_id + revision`；revision 不符回覆「這張卡片已過期」 |
| LINE 重送同一個 Webhook | `inbound_events (channel, event_id)` 去重；任務另有 `dedup_key` 唯一鍵 |
| 核准後執行到一半當機 | 會議寫入帶冪等鍵 `<task>:r<revision>:a<i>`（唯一索引），重跑不會多建一場會 |
| 草擬到一半 Pod 被砍 | 任務有租約（`TASK_LEASE`）與 fencing token（`attempt`）；租約逾時後由 reconciler 重新排入，舊 worker 的寫入會被擋下 |
| Bus 中的訊息遺失（in-process） | `AdvanceTask` 是 level-triggered 且冪等的；每個副本定期執行 reconciler 掃描「該動卻沒動」的任務 |
| 卡片／回報發送失敗 | `card_delivered_revision`、`closure_notified_at` 記錄是否已送達，未送達者由 reconciler 補送 |
| Agent 自己亂寫資料 | EmployeeAgent 只拿得到**唯讀**工具；有副作用的動作只能以 `PlannedAction` 形式放進草稿，核准後由 Orchestrator 執行 |

**完全無狀態**：任務、草稿、LLM 對話紀錄（重擬時回放）、稽核事件（`task_events`）、去重紀錄全部存在 PostgreSQL。
任何一個副本都可以接手任何一步——實際驗證過：卡片送出後重啟 app 容器，新行程照樣完成核准與回報。

---

## 用 Docker Compose 啟動

```bash
cp .env.example .env        # 依下表填寫
docker compose up --build   # 或 make up（背景執行）
```

啟動後：

```bash
curl -s localhost:8080/healthz   # {"status":"ok"}
curl -s localhost:8080/readyz    # {"channels":["mock"],"checks":{"postgres":"ok"},"status":"ready"}
make demo                        # 透過 mock channel 跑完整劇本
```

### `.env` 怎麼填

**情境 A：還沒有任何金鑰，只想看流程**

```dotenv
LLM_PROVIDER=mock
```

**情境 B：正式 Demo（真實 LLM + LINE）**

```dotenv
LLM_PROVIDER=openai
LLM_BASE_URL=https://api.openai.com/v1
LLM_API_KEY=sk-...
LLM_MODEL=gpt-4o-mini
STT_MODEL=whisper-1

LINE_CHANNEL_SECRET=...
LINE_CHANNEL_ACCESS_TOKEN=...
SEED_BOSS_LINE_ID=U...     # 老闆的 LINE userId（取得方式見下一節）
SEED_STAFF_LINE_ID=U...    # 小明的 LINE userId
```

切換 LLM 供應商只要改三個變數：

| 供應商 | `LLM_BASE_URL` | `LLM_MODEL` 範例 | 語音轉文字 |
| --- | --- | --- | --- |
| OpenAI | `https://api.openai.com/v1` | `gpt-4o-mini` | `STT_MODEL=whisper-1` |
| Google Gemini | `https://generativelanguage.googleapis.com/v1beta/openai` | `gemini-2.5-flash` | Gemini 的 OpenAI 相容端點沒有 `/audio/transcriptions`，請另外設定 `STT_BASE_URL` / `STT_API_KEY` 指向有提供的服務（OpenAI、LiteLLM…），或只用文字 Demo |
| LiteLLM Proxy | `http://litellm:4000/v1` | proxy 上設定的模型名稱 | proxy 有設定轉寫模型即可（`STT_MODEL=<名稱>`） |

> `docker compose` 會自動把 `DATABASE_URL` 與 `HTTP_ADDR` 覆寫成容器內的值，`.env` 裡的這兩項只影響 `make run`（本機直接執行）。
> `.env` 已列在 `.gitignore`，請勿提交。

---

## LINE 現場 Demo（ngrok / cloudflared）

需要 **兩個 LINE 帳號**（一個當老闆、一個當小明；同一個帳號不能同時綁兩個身分）。

### 1. 建立 Messaging API channel

1. 到 [LINE Official Account Manager](https://manager.line.biz/) 建立一個官方帳號，在「設定 → Messaging API」啟用 Messaging API。
2. 到 [LINE Developers Console](https://developers.line.biz/console/) 打開該 channel：
   - **Basic settings → Channel secret** → 填入 `LINE_CHANNEL_SECRET`
   - **Messaging API → Channel access token (long-lived) → Issue** → 填入 `LINE_CHANNEL_ACCESS_TOKEN`
3. 在 Official Account Manager 的「回應設定」：**關閉「自動回應訊息」**、**開啟「Webhook」**（否則使用者會同時收到罐頭回覆）。

### 2. 啟動服務並開隧道

```bash
docker compose up --build -d

# 擇一：
ngrok http 8080
cloudflared tunnel --url http://localhost:8080
```

記下隧道給的 HTTPS 網址（例如 `https://abcd-1234.ngrok-free.app`）。

### 3. 設定 Webhook

在 LINE Developers Console → **Messaging API → Webhook settings**：

- **Webhook URL**：`https://<隧道網址>/webhooks/line`
- 按 **Verify**，應顯示 Success
- 開啟 **Use webhook**

### 4. 綁定兩個 Demo 帳號

1. 兩支手機都掃 Messaging API 分頁上的 QR code，把 Bot 加為好友。
2. 各自傳任意訊息給 Bot，Bot 會回覆：

   ```text
   您好！這個帳號尚未綁定員工身分，暫時無法使用助理。
   請將以下資訊提供給系統管理員完成綁定：
   平台：line
   帳號 ID：U4af4980629f0c3f5a0e0e2d6c6e0b6d1
   ```

3. 把兩個 `U` 開頭的 userId 填進 `.env`：

   ```dotenv
   SEED_BOSS_LINE_ID=U...   # 老闆那支手機
   SEED_STAFF_LINE_ID=U...  # 小明那支手機
   ```

4. `docker compose up -d` 讓 app 以新設定重啟（啟動時自動綁定，可重複執行）。

### 5. 開始 Demo

| 步驟 | 誰 | 動作 | 預期畫面 |
| --- | --- | --- | --- |
| 1 | 老闆 | 傳文字或**按住麥克風錄語音**：「幫我叫小明查一下大安科技上季的報價，順便約下週三下午跟他們開檢討會。」 | 立刻收到「已交辦給王小明的助理處理」 |
| 2 | 小明 | 等幾秒 | 收到審批卡片（Flex Message）：交辦主管、任務摘要、報價重點、建議會議時段、兩顆按鈕 |
| 3 | 小明 | 點「退回修改」，輸入「改成下週四早上」 | 收到第 2 版卡片，會議時段改為下週四早上 |
| 4 | 小明 | 點「核准並回報老闆」 | 收到「已結案」通知 |
| 5 | 老闆 | — | 收到結構化結案回報（報價重點、已排定會議、執行結果） |
| 6 | 小明 | 再點一次「核准」 | 回覆「已經核准過了，不需要重複操作」，行事曆不會多一場會 |

現場小提醒：

- **推播額度**：審批卡片與結案回報是主動推播（push），會計入官方帳號的每月免費訊息則數；即時回覆（reply）不計。Demo 前確認額度沒用完。
- **隧道網址會變**：免費版 ngrok / cloudflared quick tunnel 每次重啟都換網址，記得回 Console 更新 Webhook URL。
- **想重來一次**：`make reset && make up` 清空資料庫（示範資料會自動重建）。
- **看發生了什麼事**：`make logs`（JSON 日誌，每筆帶 `task_id`）；`make psql` 後查 `tasks`、`task_events`、`mock_meetings`。

---

## 免 LINE 本機測試（CLI 與 curl）

mock channel 與 LINE 走**完全相同**的路徑（`POST /webhooks/{channel}` → Registry → Orchestrator），差別只在 adapter。
開發環境預設啟用（`MOCK_CHANNEL_ENABLED=true`）；`APP_ENV=production` 預設關閉。

### CLI（`cmd/mockcli`）

```bash
make demo                                   # 自動跑完整劇本
make chat-boss                              # 互動模式：扮演老闆
make chat-staff                             # 互動模式：扮演小明（另開一個終端機）

go run ./cmd/mockcli send -as mock-boss -wait 30s "幫我叫小明查一下大安科技上季的報價，順便約下週三下午跟他們開檢討會。"
go run ./cmd/mockcli send -as mock-boss -voice "幫我叫小明..."   # 走語音轉文字路徑
go run ./cmd/mockcli outbox  -as mock-xiaoming                   # Bot 傳給小明的所有訊息
go run ./cmd/mockcli reject  -as mock-xiaoming -comment "改成下週四早上"
go run ./cmd/mockcli approve -as mock-xiaoming
```

全域選項：`-url`（預設 `http://localhost:8080`，或環境變數 `ORG_AGENT_URL`）、`-token`（或 `MOCK_CHANNEL_TOKEN`）。
內建帳號：`mock-boss`、`mock-xiaoming`、`mock-xiaohua`、`mock-meiling`、`mock-ajie`。

### 純 curl

```bash
B=http://localhost:8080

# 1) 老闆交辦
curl -s -X POST $B/webhooks/mock -H 'Content-Type: application/json' \
  -d '{"user_id":"mock-boss","text":"幫我叫小明查一下大安科技上季的報價，順便約下週三下午跟他們開檢討會。"}'
# → {"accepted":1}

# 2) 老闆收到的回覆（wait = 最多長輪詢幾秒）
curl -s "$B/mock/outbox?user_id=mock-boss&wait=5"

# 3) 小明收到的審批卡片；actions[].task_id / revision 就是按鈕內容
curl -s "$B/mock/outbox?user_id=mock-xiaoming&wait=20"

# 4) 小明點「退回修改」，再輸入修改意見（把 <TASK_ID> 換成上一步看到的值）
curl -s -X POST $B/webhooks/mock -H 'Content-Type: application/json' \
  -d '{"user_id":"mock-xiaoming","action":{"type":"reject","task_id":"<TASK_ID>","revision":1}}'
curl -s -X POST $B/webhooks/mock -H 'Content-Type: application/json' \
  -d '{"user_id":"mock-xiaoming","text":"改成下週四早上"}'

# 5) 小明核准第 2 版
curl -s -X POST $B/webhooks/mock -H 'Content-Type: application/json' \
  -d '{"user_id":"mock-xiaoming","action":{"type":"approve","task_id":"<TASK_ID>","revision":2}}'

# 6) 老闆收到結案回報（after = 只看序號大於此值的訊息）
curl -s "$B/mock/outbox?user_id=mock-boss&after=1&wait=15"
```

事件格式（`POST /webhooks/mock`，可單筆或 `{"events":[...]}`）：

| 欄位 | 說明 |
| --- | --- |
| `user_id` | 必填，mock 帳號 |
| `type` | `text`（預設）、`voice`、`action`、`follow` |
| `text` | 訊息內容；`voice` 時代表「說了什麼」 |
| `audio_base64` | 選填，真的把音檔送去 STT |
| `action` | `{"type":"approve"\|"reject","task_id":"…","revision":1,"comment":"…"}` |
| `action_data` | 也可以直接貼 outbox 裡 `actions[].data` 的字串 |
| `event_id` | 選填；重送相同 `event_id` 可測試 Webhook 去重 |

設定了 `MOCK_CHANNEL_TOKEN` 時，所有 mock 請求都要帶標頭 `X-Mock-Token: <token>`。

---

## 環境變數

完整清單與說明見 [`.env.example`](.env.example)。設定在啟動時集中驗證，有問題會一次列出所有錯誤後結束。

| 變數 | 預設 | 說明 |
| --- | --- | --- |
| `APP_ENV` | `development` | `production` 時 mock channel 預設關閉 |
| `HTTP_ADDR` | `:8080` | 監聽位址 |
| `LOG_LEVEL` / `LOG_FORMAT` | `info` / `json` | `slog` 輸出 |
| `APP_TIMEZONE` | `Asia/Taipei` | 「下週三」「上季」以此時區計算 |
| `SHUTDOWN_TIMEOUT` | `25s` | Graceful shutdown 上限（需小於 K8s `terminationGracePeriodSeconds`） |
| `STORAGE_DRIVER` | `postgres` | `memory` 僅供本機試玩與測試 |
| `DATABASE_URL` | — | PostgreSQL 連線字串（`postgres` 時必填） |
| `LLM_PROVIDER` | `openai` | `mock` = 離線假模型 |
| `LLM_BASE_URL` / `LLM_API_KEY` / `LLM_MODEL` | — | OpenAI 相容端點 |
| `STT_MODEL` | `whisper-1` | 語音轉文字模型 |
| `STT_BASE_URL` / `STT_API_KEY` | 同 LLM | 語音轉文字改走另一個端點時使用 |
| `LINE_CHANNEL_SECRET` / `LINE_CHANNEL_ACCESS_TOKEN` | — | 兩者皆填才啟用 LINE |
| `SEED_BOSS_LINE_ID` / `SEED_STAFF_LINE_ID` | — | 啟動時綁定 Demo 帳號 |
| `SEED_DEMO_DATA` | `true` | 每次啟動刷新 Mock CRM 與行事曆 |
| `MOCK_CHANNEL_ENABLED` / `MOCK_CHANNEL_TOKEN` | dev 啟用 / 空 | 免 LINE 測試通路 |
| `TASK_LEASE` / `TASK_MAX_ATTEMPTS` / `RECONCILE_INTERVAL` | `3m` / `3` / `30s` | 任務租約、重試上限、對帳週期 |
| `BUS_WORKERS` / `BUS_QUEUE_SIZE` / `BUS_MAX_ATTEMPTS` | `8` / `256` / `5` | in-process bus |
| `AGENT_MAX_STEPS` | `8` | 單次草擬最多幾輪工具呼叫 |

---

## 測試

```bash
make test               # go test -race ./...（記憶體後端，不需要資料庫）
make test-integration   # 自動起一個 PostgreSQL 16 容器，用真實資料庫重跑全部測試
make lint               # gofmt + go vet
make cover              # 覆蓋率報告
```

端到端整合測試在 [`internal/app/e2e_test.go`](internal/app/e2e_test.go)，使用 **mock channel + mock LLM**，
透過真正的 HTTP handler 打 `POST /webhooks/mock`，涵蓋：

- 老闆交辦 → 任務落地（`DISPATCHED`）→ 立即回覆
- EmployeeAgent 呼叫 CRM 與行事曆工具 → `WAITING_APPROVAL` → 審批卡片內容（報價編號、金額、建議時段）
- 退回修改 → 輸入回饋 → 第 2 版卡片（時段改為下週四早上）
- 核准 → 行事曆寫入**恰好一筆**會議 → `COMPLETED` → 承辦人通知 + 老闆結案回報
- **冪等**：12 個並行的重複核准點擊只產生一場會議、一份回報；舊卡片點擊被拒；Webhook 重送只建立一個任務
- 語音訊息派工、未綁定帳號、非承辦人點擊等防護

同一組測試在設定 `TEST_DATABASE_URL` 時會對真實 PostgreSQL 再跑一遍（各自使用隔離的 schema）。
儲存層另有一套共用的一致性測試（`storagetest`），確保記憶體與 PostgreSQL 兩種實作行為一致。
CI（GitHub Actions，`.github/workflows/ci.yml`）每次 push 都會跑 gofmt、`go vet`、對 PostgreSQL 16 的完整測試，以及 `docker build`。

---

## 部署到 Kubernetes

`deploy/k8s/` 提供一組 Kustomize manifests：

```bash
# 1. 建置並推送映像檔
docker build -t ghcr.io/<your-org>/org-agent:v0.1.0 .
docker push ghcr.io/<your-org>/org-agent:v0.1.0
#    並修改 deploy/k8s/kustomization.yaml 的 images.newName / newTag

# 2. 建立 Secret（請勿把真實金鑰提交進版本庫）
kubectl create namespace org-agent
kubectl -n org-agent create secret generic org-agent-secrets \
  --from-literal=DATABASE_URL='postgres://user:pass@pg-host:5432/orgagent?sslmode=require' \
  --from-literal=LLM_API_KEY='sk-...' \
  --from-literal=LINE_CHANNEL_SECRET='...' \
  --from-literal=LINE_CHANNEL_ACCESS_TOKEN='...' \
  --from-literal=SEED_BOSS_LINE_ID='U...' \
  --from-literal=SEED_STAFF_LINE_ID='U...'

# 3. 套用（先把 ingress.yaml 的 host 換成你的網域）
kubectl apply -k deploy/k8s
```

已為 K8s 準備好的部分：

- **無狀態 + 多副本**：預設 2 個副本、HPA、PDB；所有協調都靠資料庫的 CAS 與租約，不需要 sticky session 或 leader election。
- **探針**：`livenessProbe` → `/healthz`；`readinessProbe` / `startupProbe` → `/readyz`（會實際 ping 資料庫）。
- **優雅關閉**：收到 SIGTERM 後先讓 `/readyz` 回 503 → 停止接收新連線 → 等待進行中的請求與 bus 工作完成 → 關閉資料庫連線。
  `preStop` sleep 5s + `SHUTDOWN_TIMEOUT=25s` < `terminationGracePeriodSeconds=40`。
- **安全**：distroless static 映像檔、非 root（UID 65532）、唯讀根檔案系統、drop ALL capabilities、無 shell。
  健康檢查用二進位檔自帶的 `org-agent healthcheck` 子指令。
- **資料庫遷移**：啟動時自動執行（以 advisory lock 序列化，多副本同時啟動也安全）。

---

## 擴充指南

### 新增 Slack / Teams

路由與核心**完全不用改**：

1. 在 `internal/adapters/channel/slack/` 實作 `ports.ChannelAdapter`：
   - `Type()` 回傳 `domain.ChannelSlack`（常數已定義；Teams 為 `domain.ChannelTeams`）
   - `ParseWebhook`：驗證 `X-Slack-Signature`，把 message / `block_actions` 事件轉成 `domain.IncomingEvent`
     （按鈕的 `value` 直接放 `CardAction.Encode()` 的字串，收到時用 `domain.ParseCardAction` 還原）
   - `SendMessage`：把 `domain.ApprovalCard` 畫成 Block Kit（Teams 則是 Adaptive Card），純文字走 `chat.postMessage`
2. 在 `internal/config` 加上 `SLACK_SIGNING_SECRET`、`SLACK_BOT_TOKEN`。
3. 在 `internal/app/app.go` 的 `newChannels` 註冊：`registry.Register(slackAdapter)`。
4. `POST /webhooks/slack` 立即可用；在 `employee_identities` 新增 `(employee_id, 'slack', 'U…')` 即完成綁定。

同一位員工可以同時有多個通路的身分，Orchestrator 會依身分表決定訊息送往何處。

### 接上 MCP（Model Context Protocol）

`ports.ToolProvider` 是預留的擴充點：

```go
type ToolProvider interface {
    Name() string
    Tools(ctx context.Context) ([]Tool, error)
}
```

1. 在 `internal/adapters/tools/mcp/` 寫一個 MCP client adapter：連上 MCP server、`tools/list` 取得清單，
   把每個遠端工具包成 `ports.Tool`（`Spec()` 帶 JSON Schema；`Execute()` 轉呼叫 `tools/call`）。
2. 在 composition root 呼叫 `registry.RegisterProvider(ctx, mcpProvider)`。
3. **務必標示 `ToolSpec.Mutating`**：唯讀工具可直接給 EmployeeAgent 使用；有副作用的工具只會在承辦人核准後由 Orchestrator 執行，維持 human-in-the-loop。

### 把 EventBus 換成 NATS / Kafka

實作 `ports.EventBus`（`Publish` / `Subscribe` / `Start` / `Close`）並在 `app.go` 替換即可。語意要求只有兩點，
正好對應 JetStream / Kafka 的原生能力：**at-least-once** 與**同一個 key 依序處理**（`BusMessage.Key` = task id → partition key）。
Handler 本身是冪等的，所以重送無害。

### 接上真實的 CRM / 行事曆

實作 `ports.CRMGateway`、`ports.CalendarGateway`（例如 Salesforce、Google Calendar），在 `app.go` 換掉 mock 實作，
並設定 `SEED_DEMO_DATA=false`。`CreateMeeting` 必須支援冪等鍵（多數行事曆 API 可用自訂 event id 達成）。

---

## 已知限制與尚未驗證的部分

誠實列出，方便評估下一步：

- **尚未以真實 LINE 帳號與真實 LLM 金鑰實測**。LINE adapter 以官方 SDK 與文件實作並有 golden test；LLM client 以假的 HTTP 伺服器測試。
  現場 Demo 前請先照[上面的步驟](#line-現場-demongrok--cloudflared)完整走一遍。
- **in-process bus 不持久**：已排入但尚未處理的訊息在行程崩潰時會遺失。任務本身不會丟（reconciler 會從資料庫撿回來），
  但要等一個 `RECONCILE_INTERVAL`。要更即時請換成 NATS / Kafka。
- **Mock CRM / 行事曆**：資料存在 `mock_quotes`、`mock_meetings`，僅供 Demo。
- **權限模型刻意簡化**：只有「主管可交辦給直屬下屬」「只有承辦人能核准自己的任務」兩條規則。
- **離線假模型不代表真實模型的表現**：`LLM_PROVIDER=mock` 只認得 Demo 句型。
- **LINE 推播額度**：審批卡片與結案回報屬於 push message，受官方帳號方案的每月則數限制。

---

## 疑難排解

| 症狀 | 檢查 |
| --- | --- |
| LINE Console 按 Verify 失敗 | 隧道是否還活著？URL 結尾是 `/webhooks/line` 嗎？`curl https://<隧道>/readyz` 的 `channels` 有沒有 `line`（沒有代表 secret / token 沒填） |
| Webhook 回 401 | `LINE_CHANNEL_SECRET` 填錯（注意不是 access token） |
| Bot 回覆「尚未綁定」 | `SEED_BOSS_LINE_ID` / `SEED_STAFF_LINE_ID` 沒填或填成加好友用的 ID；填好後要重啟 app |
| 同時收到罐頭訊息 | Official Account Manager 的「自動回應訊息」沒關 |
| 老闆收到回覆但小明沒收到卡片 | `make logs` 看 `task_id` 的錯誤：常見是 LLM 金鑰／模型名稱錯誤，或小明的帳號沒加 Bot 好友（push 會失敗） |
| 語音訊息回覆無法辨識 | 供應商沒有 `/audio/transcriptions`（例如 Gemini）→ 設定 `STT_BASE_URL` / `STT_API_KEY` |
| `/readyz` 回 503 | 資料庫連不上；`docker compose ps` 確認 postgres 為 healthy |
| mock 請求回 404 | `MOCK_CHANNEL_ENABLED` 不是 `true`（production 預設關閉） |
| 「下週三」算錯日 | 確認 `APP_TIMEZONE`；日期一律以該時區的「今天」為基準 |

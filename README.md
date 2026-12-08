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
6. [Demo 前自我檢查（make preflight）](#demo-前自我檢查make-preflight)
7. [LINE 現場 Demo（ngrok / cloudflared）](#line-現場-demongrok--cloudflared)
8. [免 LINE 本機測試（CLI 與 curl）](#免-line-本機測試cli-與-curl)
9. [環境變數](#環境變數)
10. [測試](#測試)
11. [部署到 Kubernetes](#部署到-kubernetes)
12. [擴充指南：Slack / Teams、MCP、NATS / Kafka、真實 CRM](#擴充指南)
13. [已知限制與尚未驗證的部分](#已知限制與尚未驗證的部分)
14. [疑難排解](#疑難排解)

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

`make run-offline` 不使用 `.env` 裡的 LINE 與 LLM 設定（強制使用記憶體儲存、假模型與 mock channel），
所以就算 `.env` 已經填好正式 Demo 的金鑰，它仍然是現場出狀況時可以立刻切換的備案。
`.env` 裡有讀不懂的行（見[環境變數](#環境變數)的規則）或無效的設定值時，它會印出警告、略過 `.env` 的設定，改用預設值啟動，不會因此起不來
（讀得懂的 `.env` 會盡量保留 `HTTP_ADDR` 與 `MOCK_CHANNEL_TOKEN` 兩項，因為 `make demo`、`make chat-*` 也是從同一個檔案讀這兩項；
沒有設定 `HTTP_ADDR` 或它保留不了時聽在 `127.0.0.1:8080`。警告訊息會寫出保留了哪幾項與實際監聽的位址；`make demo` 連不上時加上 `BASE_URL=http://localhost:8080`）。
唯一會讓它因為 `.env` 而停下來的情況，是你在命令列或環境變數另外指定了對外的位址（例如 `HTTP_ADDR=:8080 make run-offline`），而 `.env` 讀不懂或裡面的 token 無效：
它不會讓沒有 token 的 mock channel 對外開放，訊息會寫出原因與處理方式。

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
    ORC->>DB: 事件先落地（inbound_events）再回 200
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

內建示範資料（啟動時與每天換日時，都會以「今天」為基準重新產生，所以「上季」「下週三」永遠查得到東西；
助理建立的會議不會被清掉）：

| 類別 | 內容 |
| --- | --- |
| 組織 | 林志豪（總經理，老闆）、王小明（別名「小明」）、陳小華、張美玲（財務經理）、李志傑 |
| Mock CRM | 5 筆報價：大安科技 ×2（上季，合計 NT$1,449,000）、宏遠電子、聯合精密、北辰生醫 |
| Mock 行事曆 | 小明本週與下週共 13 筆行程（另有陳小華 1 筆）；下週三下午第一個空檔是 14:00，下週四早上是 10:00。助理建立的會議會保留：同一個資料庫排練過幾次之後這些時段會被占掉，助理會改提最接近的空檔並在備註說明；要回到原始劇本請 `make reset && make up`（compose）或重新啟動 `make run-offline` |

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
│   ├── server/main.go          # 進入點：設定、slog、訊號處理、graceful shutdown；另有 preflight / healthcheck / version 子指令
│   └── mockcli/                # 免 LINE 的本機測試 CLI（demo / chat / send / approve / reject / outbox）
├── internal/
│   ├── config/                 # 環境變數 → 型別化設定（集中驗證、機敏值遮罩）
│   ├── domain/                 # 核心模型：Employee, Identity, Task, IncomingEvent(=UnifiedEvent), OutboundMessage, ApprovalCard
│   ├── ports/                  # 介面：ChannelAdapter, ChannelRegistry, LLMProvider, Tool, TaskRepository, EventBus …
│   ├── agent/
│   │   ├── supervisor.go       # 主管端：意圖解析、找下屬、產生派工計畫、結案報告
│   │   └── employee.go         # 員工端：工具呼叫迴圈、草稿、依回饋重擬（只拿得到唯讀工具）
│   ├── service/                # Orchestrator：orchestrator.go（收件、對帳）、incoming.go（訊息處理與派工）、actions.go（核准／退回）、
│   │                           # advance.go（草擬與執行）、notify.go（卡片與結案發送）、messages.go（使用者看到的文字）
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
│   │   │   ├── sanitize/       # 寫入前清掉 NUL 與無效 UTF-8，讓兩種實作行為一致
│   │   │   └── storagetest/    # 兩種儲存實作共用的一致性測試
│   │   └── bus/                # EventBus：in-process 分區 worker pool（可替換為 NATS / Kafka）
│   ├── preflight/              # org-agent preflight：Demo 前對資料庫、LLM、語音轉文字、LINE 的自我檢查
│   └── app/                    # composition root + 端到端整合測試（e2e_*_test.go）
├── migrations/                 # 0001_init … 0005_inbox_processing_claim、R__demo_data（embed.FS，啟動時自動執行）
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
    // 純文字、ApprovalCard、TaskReport；怎麼畫由 adapter 決定（LINE → Flex Message）。
    // msg.IdempotencyKey 非空時，同一個 key 重送不可讓使用者收到兩次（LINE → X-Line-Retry-Key）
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
| `TaskRepository` / `EmployeeRepository` | 任務（CAS 轉移、租約、送達紀錄）、稽核事件、員工與身分 | `storage/postgres`、`storage/memory` |
| `EventInbox` / `ConversationRepository` | Webhook 事件落地、去重與重新派送；主管與助理的對話紀錄 | `storage/postgres`、`storage/memory` |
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
    WAITING_APPROVAL --> REVISING: 退回時直接附上修改意見
    IN_PROGRESS --> DISPATCHED: 草擬失敗或被中斷，稍後重試（第 1 版）
    IN_PROGRESS --> REVISING: 草擬失敗或被中斷，稍後重試（重擬中）
    APPROVED --> REVISING: 核准的動作已無法執行（時段被占用或已過期）→ 自動重擬
    IN_PROGRESS --> FAILED: 重試次數用盡
    WAITING_APPROVAL --> FAILED: 審批卡片持續送不到承辦人
    APPROVED --> FAILED: 執行多次失敗
    COMPLETED --> [*]
    FAILED --> [*]
```

| 風險 | 作法 |
| --- | --- |
| 重複點擊「核准」／兩個副本同時處理 | 所有狀態轉移都是 SQL **compare-and-swap**（`WHERE status = $from AND revision = $rev`）；輸的一方收到 `ErrConflict`，回覆「已經核准過了」而不重做 |
| 點了舊卡片 | 按鈕資料帶 `task_id + revision`；revision 不符回覆「這張卡片已過期」 |
| LINE 重送同一個 Webhook | `inbound_events (channel, event_id)` 去重；任務另有 `dedup_key` 唯一鍵（`<channel>:<event>:<assignee>:<n>`） |
| 收到 Webhook 後、處理前當機或被重啟 | 事件本身（payload）在回 200 之前就寫進 `inbound_events`；reconciler 會把「上次派送或開始處理後」超過 `IncomingGrace`（預設 5 分鐘，`LLM_TIMEOUT` × 重試次數需要更久時自動加長）仍未處理完的事件重新派送；每次派送在 bus 內最多嘗試 `BUS_MAX_ATTEMPTS` 次（含第一次），派送 5 次仍未成功才放棄並請使用者重傳。因為關機而中斷的處理會立刻交還，下一輪對帳（`RECONCILE_INTERVAL`）就由其他副本接手，不必等 5 分鐘 |
| 同一則訊息被處理兩次（重新派送與原本的處理撞在一起） | 每一份排進佇列的副本都帶著派送序號，開始處理前先向收件匣登記（`StartProcessing`）：事件已經處理過、或另一份副本正在處理中，這一份就直接丟棄；先輪到的那一份先做，不論它是第幾次派送（所以佇列塞車時不會每一份都被後來的派送作廢）。處理中的事件不會再被派出去，而且單次處理有時間上限，一定在可以重新派送之前結束。所以同一時間只會有一個 worker 在處理同一則訊息（前提：各副本的時鐘誤差加上資料庫延遲在保留的 30 秒內，扣掉標記「已處理」的時間後，實際能容忍的時鐘誤差約 20 秒；而且所有副本的 `LLM_PROVIDER`、`LLM_TIMEOUT`、`LLM_MAX_RETRIES` 要相同，因為 `IncomingGrace` 是由它們算出來的——調整這三項時請看[部署到 Kubernetes](#部署到-kubernetes) 的提醒） |
| 核准後執行到一半當機 | 會議寫入帶冪等鍵 `<task>:r<revision>:a<i>`（唯一索引），重跑不會多建一場會 |
| 核准時時段已被占用或已過期 | 建立會議前重新檢查行事曆；無法執行時任務退回重擬（`APPROVED → REVISING`），承辦人會收到說明與新的審批卡片，不會重複訂會議 |
| 草擬到一半 Pod 被砍 | 任務有租約（`TASK_LEASE`）與 fencing token（`attempt`）；被關機中斷的草擬會立刻釋放租約，當機的則在租約逾時後由 reconciler 重新排入，舊 worker 的寫入會被擋下 |
| Bus 中的訊息遺失（in-process） | `AdvanceTask` 是 level-triggered 且冪等的；每個副本定期執行 reconciler 掃描「該動卻沒動」的任務與事件 |
| 卡片／回報發送失敗 | 逐項記錄是否送達（`card_delivered_revision`、`report_delivered_at`、`closure_notified_at`）：老闆的結案回報一旦記錄為已送達就不會再送，承辦人的通知一直失敗也不會連帶重送回報；只有「已送出但來不及記錄」這類極端情況會以同一個冪等鍵重送（LINE 以 `X-Line-Retry-Key` 在 24 小時內擋下，其他通路要靠各自 adapter 去重）。從第一次失敗起超過 10 分鐘**而且**至少 5 輪傳送都失敗才停止重試。「一輪」是一則 bus 訊息連同它在幾秒內的快速重試，只算一次失敗；下一輪由 reconciler 在一個對帳週期（`RECONCILE_INTERVAL`）之後發起（多個副本各有自己的 reconciler，同一個週期內可能各發起一輪，5 輪會比較快湊滿，10 分鐘的條件不受影響）。所以一次短暫斷線、或筆電休眠／服務重啟前後各失敗一次，都不會讓任務失敗——醒來之後還要再連續失敗好幾輪才會放棄：卡片送不到 → 任務失敗並回報老闆 |
| 兩個副本同時替同一個任務結案 | 發送結案訊息前先以 compare-and-swap 取得「結案發送權」（`closure_claimed_until`，保留 2 分鐘），正常情況下同一時間只有一個副本在送；發送失敗時立刻交還發送權讓下一次重試接手，而且只會交還自己拿到的那一次。取得發送權的 worker 若當機，要等發送權過期（最多 2 分鐘）才由其他副本補送 |
| 使用者貼了資料庫不接受的字元（NUL、壞掉的 UTF-8） | 進門時就清掉（`IncomingEvent.Sanitized`），不會讓 Webhook 回 500 |
| 交辦給沒有綁定聊天帳號的人 | 派工當下就檢查，直接回覆主管「○○還沒有綁定可用的聊天帳號，助理聯絡不到，這項工作沒有交辦。請先請系統管理員完成帳號綁定，再重新交辦。」 |
| Agent 自己亂寫資料 | EmployeeAgent 只拿得到**唯讀**工具；有副作用的動作只能以 `PlannedAction` 形式放進草稿，核准後由 Orchestrator 執行 |

**完全無狀態**：任務、草稿、員工助理的 LLM 對話紀錄（重擬時回放）、主管與助理的對話紀錄（`conversation_turns`，讓主管回答助理的追問時不會失去上下文；只保留 24 小時）、
稽核事件（`task_events`）、尚未處理的 Webhook 事件全部存在 PostgreSQL。
任何一個副本都可以接手任何一步——實際驗證過：卡片送出後重啟 app 容器，新行程照樣完成核准與回報；
直接在資料庫放一筆「已接收但未處理」的事件，reconciler 也會把它撿回來建立任務並回覆主管。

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
make demo                        # 透過 mock channel 跑完整劇本（情境 A）
```

> 8080 被占用時在 `.env` 設定 `APP_PORT`（例如 `APP_PORT=18080`）：上面的 `curl` 改用那個埠，
> `make demo`、`make chat-*` 要加上 `BASE_URL=http://localhost:18080`（`make up` 會等 app 通過健康檢查，再印出 compose 實際發佈的網址；啟動失敗時會提示去看日誌並以錯誤結束），ngrok / cloudflared 也要指向它。

> `.env` 填了 LINE 金鑰之後（情境 B），`channels` 會變成 `["line"]`，mock channel 自動關閉，`make demo` 會得到 404——
> 這是刻意的安全預設，說明與同時啟用的方法見[免 LINE 本機測試](#免-line-本機測試cli-與-curl)。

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
LLM_MODEL=gpt-6-luna
LLM_REASONING_EFFORT=none   # GPT-6 系列在 Chat Completions 上要設為 none 才能呼叫工具
STT_MODEL=gpt-transcribe

LINE_CHANNEL_SECRET=...
LINE_CHANNEL_ACCESS_TOKEN=...
SEED_BOSS_LINE_ID=U...     # 老闆的 LINE userId（取得方式見 LINE 現場 Demo）
SEED_STAFF_LINE_ID=U...    # 小明的 LINE userId
```

切換 LLM 供應商只需要改這幾個變數，程式不用動：

| 供應商 | `LLM_BASE_URL` | `LLM_MODEL` | `LLM_REASONING_EFFORT` | 語音轉文字 |
| --- | --- | --- | --- | --- |
| OpenAI | `https://api.openai.com/v1` | `gpt-6-luna` | `none` | `STT_MODEL=gpt-transcribe`（`/audio/transcriptions`，接受 M4A） |
| Google Gemini | `https://generativelanguage.googleapis.com/v1beta/openai` | `gemini-3.5-flash-lite` | 留空 | `STT_MODEL=gemini-3.5-flash-lite`；`STT_MODE=auto` 會自動改走 Gemini **原生** `generateContent`（OpenAI 相容層沒有轉寫端點，`input_audio` 也不保證收 M4A） |
| LiteLLM Proxy 等相容服務 | `http://litellm:4000/v1` | proxy 上的聊天模型名稱 | 視模型而定 | `STT_MODEL=<proxy 上的轉寫模型名稱>` |

> **模型名稱沒有內建預設值**，`LLM_MODEL` 必填。各家模型汰換得很快：上表取自 2026 年 12 月的官方文件
> （例如 OpenAI 的 `gpt-4o-mini`、`whisper-1` 與 Google 的 `gemini-2.5-flash` 都已公告停用或已停用），
> 而且**我們沒有任何一家的金鑰，沒有實際呼叫過**。填好 `.env` 後請先執行 [`make preflight`](#demo-前自我檢查make-preflight)，
> 它會用你的金鑰實際跑一次工具呼叫與語音轉文字。
>
> `STT_MODEL` 留空 = 不做語音轉文字（收到語音時會請對方改用文字）。語音也可以指向另一個端點：
> `STT_BASE_URL` / `STT_API_KEY`（例如聊天用 LiteLLM、語音用 OpenAI）。

> `docker compose` 會自動把 `DATABASE_URL` 與 `HTTP_ADDR` 覆寫成容器內的值，`.env` 裡的這兩項只影響 `make run`（本機直接執行）。
> app 的埠預設只綁在本機（`127.0.0.1:8080`）：ngrok / cloudflared 在同一台機器上連得到，區網上的其他人連不到；
> 真的要對外開放時設定 `APP_BIND=0.0.0.0`。`.env` 已列在 `.gitignore`，請勿提交。

---

## Demo 前自我檢查（make preflight）

`make preflight`（或 `org-agent preflight`）用和伺服器**完全相同的方式**讀取 `.env`，然後實際連線檢查每一個外部服務。
它不啟動伺服器、不寫入任何資料；設定摘要不顯示任何金鑰，供應商回傳的錯誤訊息裡如果夾帶了已設定的金鑰也會先遮蔽再印出；我們手上沒有金鑰所以沒驗證過的部分，就是靠它讓你在 Demo 前自己驗證一次。

```bash
make preflight                          # 本機：go run ./cmd/server preflight
docker compose run --rm app preflight   # 用容器裡的設定與網路（資料庫位址是 compose 內的 postgres）
```

| 檢查 | 實際做了什麼 | 抓得到的問題 |
| --- | --- | --- |
| 設定 | 讀取 `.env`、載入並驗證所有環境變數，印出摘要 | `.env` 有不合規則的行（Docker Compose 會拒絕、或讀成別的值的寫法）、漏填必填項目、說明文字變成了值、mock channel 的安全規則 |
| 資料庫 | 連線、ping、比對待套用的 migration（唯讀） | `DATABASE_URL` 錯誤、資料庫沒開、版本落差 |
| LLM 工具呼叫 | 用 agent 相同的方式做一次「呼叫工具 → 回傳結果 → 收到答覆」的完整往返 | 金鑰或模型名稱錯誤、模型不支援 tool calling、`LLM_REASONING_EFFORT` 設錯、Gemini 的 thought signature 沒有被帶回 |
| 語音轉文字 | 把內建的一段 M4A 中文語音（與 LINE 語音訊息相同的格式）送去轉寫，印出結果 | `STT_MODEL` / `STT_MODE` 不對、供應商不收 M4A、端點不存在 |
| LINE | 讀取 Bot 資訊、Webhook 網址與啟用狀態，並確認 `SEED_BOSS_LINE_ID` / `SEED_STAFF_LINE_ID` 兩個帳號都已加 Bot 好友 | Access token 無效、Webhook 沒開或網址不是 `/webhooks/line`、填成加好友用的 LINE ID、還沒加好友 |

以離線設定執行時（`STORAGE_DRIVER=memory LLM_PROVIDER=mock make preflight`，也就是 `make run-offline` 用的設定）輸出長這樣；每一項失敗或警告都會附上「→ 下一步該怎麼做」：

```text
org-agent preflight：依 .env 檢查外部服務（不啟動伺服器、不修改資料）
✅ 設定：LLM=離線 mock，頻道=mock，儲存=memory，時區=Asia/Taipei
✅ 資料庫：記憶體儲存（STORAGE_DRIVER=memory）：不需連線；資料在重啟後消失，只適合本機 demo
⚠️ LLM 工具呼叫：略過：LLM_PROVIDER=mock 是離線的規則式模擬，不會連線到任何模型
   → 正式 demo 前請設定 LLM_PROVIDER=openai、LLM_BASE_URL、LLM_API_KEY 與 LLM_MODEL 後再跑一次
⚠️ 語音轉文字：略過：離線 mock LLM 不會轉錄語音，語音訊息會收到「請改用文字」的提示
⚠️ LINE：未設定（LINE_CHANNEL_SECRET / LINE_CHANNEL_ACCESS_TOKEN 為空），只能用 mock channel 測試
   → 要用 LINE demo 時，請從 LINE Developers Console 的 Messaging API channel 填入這兩個值

結果：2 項通過、3 項警告、0 項失敗
```

結束碼：沒有任何失敗是 `0`，有失敗或設定無效是 `1`，選項打錯是 `2`（可以放進部署前的檢查腳本）。

| 選項 | 說明 |
| --- | --- |
| `-skip-llm` / `-skip-stt` / `-skip-line` | 略過其中一項檢查 |
| `-audio my-voice.m4a` | 用自己的錄音取代內建樣本（建議用手機 LINE 實際錄一段再試） |
| `-timeout 2m` | 整體逾時 |
| `-v` | 把 adapter 的日誌輸出到 stderr，方便看供應商回了什麼 |

> LLM 與語音轉文字的檢查會**真的呼叫供應商**（各一次很小的請求，會產生極少量費用）。
> 內建樣本是合成語音，辨識結果只供確認「這條路是通的」；實際辨識品質請用 `-audio` 搭配真人錄音確認。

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
2. 各自傳一則**文字**訊息給 Bot（尚未綁定的帳號傳語音不會被轉寫），Bot 會回覆：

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
5. 執行 `make preflight`：確認 LINE 金鑰有效、Webhook 網址已啟用、兩個帳號都已加 Bot 好友，
   以及 LLM 與語音轉文字真的能用。

### 5. 開始 Demo

| 步驟 | 誰 | 動作 | 預期畫面 |
| --- | --- | --- | --- |
| 1 | 老闆 | 傳文字或**按住麥克風錄語音**：「幫我叫小明查一下大安科技上季的報價，順便約下週三下午跟他們開檢討會。」 | 立刻收到「已交辦給王小明的助理處理」 |
| 2 | 小明 | 等幾秒 | 收到審批卡片（Flex Message）：交辦主管、任務摘要、報價重點、建議會議時段、兩顆按鈕 |
| 3 | 小明 | 點「退回修改」，輸入「改成下週四早上」 | 收到第 2 版卡片，會議時段改為下週四早上 |
| 4 | 小明 | 點「核准並回報老闆」 | 收到「已結案」通知 |
| 5 | 老闆 | — | 收到結構化結案回報（報價重點、已排定會議、執行結果；承辦人退回過草稿時，「修改紀錄」會寫出原因，例如「第 1 版經承辦人退回：改成下週四早上」） |
| 6 | 小明 | 再點一次「核准」 | 回覆「已經核准過了，不需要重複操作」，行事曆不會多一場會 |

現場小提醒：

- **推播額度**：審批卡片（每一版）、給老闆的結案回報，以及核准後給承辦人的「已結案」通知都是主動推播（push），會計入官方帳號的每月免費訊息則數；即時回覆（reply）不計，但回覆權杖過期或已用過時也會改用推播。一個任務至少用掉 3 則推播，Demo 前確認額度沒用完。
- **語音訊息會慢幾秒**：語音的下載與轉寫在 Webhook 請求內完成（文字訊息平常是立刻回 200、非同步處理；但同一個人緊接在語音後面送出的文字或按鈕，會等前面的語音轉寫完才回應，最久約 65 秒，以免順序顛倒），所以這些 Webhook 的回應會超過 LINE 建議的 2 秒，
  Console 的錯誤統計可能出現 `request_timeout`——功能不受影響。**請讓「Webhook redelivery」維持關閉（預設值）**；
  就算開啟，重送的事件也會被去重，不會變成兩個任務。
- **設定 LINE 之後 mock channel 會自動關閉**（它可以冒充任何員工，而 Webhook 網址是公開的）。現場要備案請用 `make run-offline`。
- **隧道網址會變**：免費版 ngrok / cloudflared quick tunnel 每次重啟都換網址，記得回 Console 更新 Webhook URL。
- **想重來一次**：`make reset && make up` 清空資料庫（示範資料會自動重建）。
- **看發生了什麼事**：`make logs`（JSON 日誌，每筆帶 `task_id`）；`make psql` 後查 `tasks`、`task_events`、`mock_meetings`。

---

## 免 LINE 本機測試（CLI 與 curl）

mock channel 與 LINE 走**完全相同**的路徑（`POST /webhooks/{channel}` → Registry → Orchestrator），差別只在 adapter。

mock channel 可以冒充任何員工，所以預設值刻意保守：

| 情況 | mock channel |
| --- | --- |
| 開發環境、**沒有**設定 LINE | 自動啟用，不需要 token（`make run-offline`、情境 A 就是這個狀態） |
| 已設定 LINE（`LINE_CHANNEL_SECRET` + `LINE_CHANNEL_ACCESS_TOKEN`） | 自動**關閉**；要同時使用請設 `MOCK_CHANNEL_ENABLED=true` **並且**設定 `MOCK_CHANNEL_TOKEN` |
| `APP_ENV=production` | 自動**關閉**；手動啟用時同樣必須設定 `MOCK_CHANNEL_TOKEN`，否則啟動失敗 |

沒有 token 的 mock channel 只應該在本機連得到，所以預設都只綁 `127.0.0.1`：`docker compose` 的對外埠（見上一節）、`.env.example` 裡的 `HTTP_ADDR=127.0.0.1:8080`（`make run`），
以及沒有另外指定 `HTTP_ADDR` 時的 `make run-offline`。如果你把 `HTTP_ADDR` 改成 `:8080` 直接對區網開放（例如 Demo 現場的 Wi-Fi），同一個網路上的人就能冒充任何員工並讀取所有 outbox——
請同時設定 `MOCK_CHANNEL_TOKEN`；啟動日誌也會對這種組合提出警告。在 production 或與 LINE 並存時 token 至少要 16 個字元（例如 `openssl rand -hex 16`）。

### CLI（`cmd/mockcli`）

```bash
make demo                                   # 自動跑完整劇本
make chat-boss                              # 互動模式：扮演老闆
make chat-staff                             # 互動模式：扮演小明（另開一個終端機）

go run ./cmd/mockcli send -as mock-boss -wait 30s "幫我叫小明查一下大安科技上季的報價，順便約下週三下午跟他們開檢討會。"
go run ./cmd/mockcli send -as mock-boss -voice "幫我叫小明..."   # 模擬語音訊息：文字直接當成轉寫結果（不經過 STT；要測 STT 請用 make preflight 或 audio_base64）
go run ./cmd/mockcli outbox  -as mock-xiaoming                   # Bot 傳給小明的所有訊息
go run ./cmd/mockcli reject  -as mock-xiaoming -comment "改成下週四早上"
go run ./cmd/mockcli approve -as mock-xiaoming
```

全域選項：`-url`（預設取自 `ORG_AGENT_URL`；否則依 `HTTP_ADDR` 的埠連到 `http://localhost:<埠>`，也就是 `http://localhost:8080`；
`HTTP_ADDR` 寫的是 `[::1]` 這類 `127.0.0.1` 以外的本機位址時就連那個位址）、`-token`（或 `MOCK_CHANNEL_TOKEN`）。
`HTTP_ADDR` 綁定特定的區網位址（例如 `192.168.1.10:8080`），或是用 docker compose 啟動而 `.env` 的 `HTTP_ADDR` 寫的不是 `127.0.0.1` 時，mockcli 推不出正確的位址，請用 `-url`（`make demo BASE_URL=http://<位址>:<埠>`）指定。
mockcli 和伺服器一樣會讀目前目錄的 `.env`，所以設定過 token 之後不用另外帶參數。
內建帳號：`mock-boss`、`mock-xiaoming`、`mock-xiaohua`、`mock-meiling`、`mock-ajie`。
outbox 的每則訊息會顯示它的冪等鍵（例如 `<task>:card:r1`、`<task>:report`），方便確認重送沒有變成兩則。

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
| `text` | 訊息內容；`voice` 且沒有附音檔時代表「說了什麼」（直接當成轉寫結果，不經過 STT） |
| `audio_base64` | 選填，真的把音檔送去 STT；離線假模型不會轉寫，會回覆「目前無法處理語音訊息」 |
| `action` | `{"type":"approve"\|"reject","task_id":"…","revision":1,"comment":"…"}` |
| `action_data` | 也可以直接貼 outbox 裡 `actions[].data` 的字串 |
| `explicit_feedback` | 選填（`text` / `voice`）；`true` 代表「這是透過退回按鈕輸入的修改意見」，等同 LINE 上以「修改意見：」開頭的訊息 |
| `event_id` | 選填；重送相同 `event_id` 可測試 Webhook 去重 |

設定了 `MOCK_CHANNEL_TOKEN` 時，所有 mock 請求都要帶標頭 `X-Mock-Token: <token>`。

---

## 環境變數

範本與說明見 [`.env.example`](.env.example)。設定在啟動時集中驗證，有問題會一次列出所有錯誤後結束。
同一份 `.env` 會被兩個程式讀取：`make run` / `make preflight`（程式自己的載入器）與 `docker compose`（Compose 自己讀，容器看不到這個檔案）。
載入器接受的每一種寫法，讀出來的值都和 Docker Compose 相同（逐項對照過，`make test-dotenv-parity` 可以用你機器上的 Docker Compose 再驗一次）；
Docker Compose 會讀成「和看起來不一樣」的寫法，載入器一律拒絕，不會自己猜：

- 同一個變數出現兩次時以最後一行為準。`make run` / `make preflight` 下，已經存在於環境變數的值不會被 `.env` 蓋掉；
  `docker compose` 下容器拿到的是 `.env` 的值，終端機裡設定的環境變數只影響 `APP_PORT`、`APP_BIND`、`POSTGRES_PORT` 這類寫在 `docker-compose.yml` 裡的項目。
- 值後面的說明要以「空白 + `#`」開頭。值留空時同一行不要加說明：`KEY=   # 說明` 在 Docker Compose 下值會變成「# 說明」。
  `make run` / `make preflight` 會指出是哪一行；用 `docker compose` 啟動時則是容器啟動失敗並指出是哪個變數（`X starts with "#"`）。也因為這條檢查，任何設定值都不能以 `#` 開頭。
- 值裡有 `$`、反斜線、雙引號或「空白 + `#`」時用單引號包起來（`KEY='p@$$w0rd'`）。值本身含有單引號、或以反斜線結尾時沒辦法這樣包（Docker Compose 會把 `\'` 當成跳脫的引號），請換一個不含這些字元的值。
- 等號兩側不要有全形空白：Docker Compose 遇到等號前面的全形空白會直接報錯，等號後面（值前面）的則會變成值的一部分。行首與值結尾的全形空白兩邊都會去掉，不影響結果。
- 檔案請存成 UTF-8 純文字：存成 UTF-16（Windows 記事本的「Unicode」）或含有 NUL 字元的檔案會被拒絕。
- 上面這些寫法只要出現一行，`make run` 與 `make preflight` 就會拒絕整個檔案：伺服器不啟動、`make preflight` 的「設定」項目失敗，訊息指出行號（認得出變數名稱時也會指出名稱），但不會印出該行的任何內容（裡面可能有金鑰）。
  **`docker compose` 多半不會拒絕**：沒有用單引號包住的 `$` 會被它展開、雙引號裡的反斜線會被它解讀，頂多印出警告，容器拿到的就是改過的值，容器裡的檢查看不出來
  （少數寫法它自己也會報錯，例如等號前面的全形空白，而且它的錯誤訊息會印出那一行的內容）。
  所以即使只用 docker compose，填好 `.env` 之後也請在本機執行一次 `make preflight`（只有它看得到這個檔案）。
- `make run-offline` 是例外（`ORG_AGENT_DOTENV=optional`）：它是現場的備案，遇到讀不懂的 `.env` 只會印出警告並略過整個檔案（裡面的 token 也一併略過）；
  `.env` 讀得懂但裡面的設定值無效時（例如 `LLM_TIMEOUT=60` 少了單位），同樣印出警告並改用預設值，只保留 `.env` 裡的 `HTTP_ADDR` 與 `MOCK_CHANNEL_TOKEN`。
  這兩項其中一項本身無效時也會被略過，另一項盡量保留；唯一的例外是 token 無效而位址不是本機（例如 `:8080`）：這時位址也一併略過、改聽 `127.0.0.1:8080`，不會在沒有 token 的情況下對外開放。
  命令列或環境變數本身給錯的值會讓它停下來，錯誤訊息會指出是哪個變數。
  另外，它不會讓沒有 token 的 mock channel 對外開放：在命令列或環境變數指定了對外的 `HTTP_ADDR`（例如 `HTTP_ADDR=:8080 make run-offline`），
  而 `.env` 讀不懂（整個檔案連同 token 被略過）或 `.env` 的 token 值無效（例如 `MOCK_CHANNEL_TOKEN='#x'`）時，它會停下來並說明原因：
  修好 `.env`、在命令列一併指定 `MOCK_CHANNEL_TOKEN`，或改用本機位址（不指定 `HTTP_ADDR` 就是 `127.0.0.1:8080`）。
  沒有 `.env`、`.env` 讀得懂而本來就沒有 token，或命令列（或環境變數）明確把 `MOCK_CHANNEL_TOKEN` 設成空值（例如 `MOCK_CHANNEL_TOKEN=`）時，對外開放是你自己指定的，它會照做，啟動日誌會提出警告。

| 變數 | 預設 | 說明 |
| --- | --- | --- |
| `APP_ENV` | `development` | `production` 時不允許記憶體儲存，mock channel 預設關閉 |
| `HTTP_ADDR` | `:8080` | 監聽位址。`.env.example` 填的是 `127.0.0.1:8080`（只綁本機）；`docker compose` 固定用容器內的 `:8080` |
| `LOG_LEVEL` / `LOG_FORMAT` | `info` / `json` | `slog` 輸出 |
| `APP_TIMEZONE` | `Asia/Taipei` | 「下週三」「上季」以此時區計算 |
| `SHUTDOWN_TIMEOUT` | `25s` | Graceful shutdown 的總預算，依序分給 HTTP 排空、bus 排空、收尾（預設 10s / 5s / 10s）；容器的寬限時間要比它長（compose 40s、K8s 45s） |
| `STORAGE_DRIVER` | `postgres` | `memory` 僅供本機試玩與測試 |
| `DATABASE_URL` | — | PostgreSQL 連線字串（`postgres` 時必填） |
| `DB_MAX_CONNS` / `DB_CONNECT_TIMEOUT` | `10` / `30s` | 連線池上限、啟動時等待資料庫的時間 |
| `LLM_PROVIDER` | `openai` | `openai` = 任何 OpenAI 相容端點；`mock` = 離線假模型 |
| `LLM_BASE_URL` / `LLM_API_KEY` | OpenAI / — | OpenAI 相容端點與金鑰 |
| `LLM_MODEL` | **無，必填** | 聊天模型（需支援 tool calling） |
| `LLM_REASONING_EFFORT` | 空（不送） | 送出 `reasoning_effort`；OpenAI GPT-6 系列要設 `none` |
| `LLM_TEMPERATURE` | 空（不送） | 部分推理模型不接受自訂溫度 |
| `LLM_TIMEOUT` / `LLM_MAX_RETRIES` | `60s` / `2` | 單次請求逾時、重試次數（408 / 409 / 425 / 429 / 5xx、逾時與連線錯誤才重試；遵守 `Retry-After`，最多等 60 秒） |
| `STT_MODEL` | 空（停用語音） | 語音轉文字模型 |
| `STT_MODE` | `auto` | `transcriptions`（`/audio/transcriptions`）、`gemini`（Google 原生 API）、`chat`（`input_audio`）、`off`；`auto` 依端點選擇 |
| `STT_LANGUAGE` / `STT_PROMPT` | `zh` / 繁體中文提示 | 語言提示與轉寫提示詞 |
| `STT_BASE_URL` / `STT_API_KEY` | 同 LLM | 語音轉文字改走另一個端點時使用 |
| `LINE_CHANNEL_SECRET` / `LINE_CHANNEL_ACCESS_TOKEN` | — | 兩者皆填才啟用 LINE |
| `SEED_BOSS_LINE_ID` / `SEED_STAFF_LINE_ID` | — | 啟動時綁定 Demo 帳號 |
| `SEED_DEMO_DATA` | `true` | 啟動時與每天換日時刷新 Mock CRM 與行事曆（助理建立的會議會保留） |
| `MOCK_CHANNEL_ENABLED` | 開發環境且未設定 LINE 時 `true`，其餘 `false` | 免 LINE 測試通路 |
| `MOCK_CHANNEL_TOKEN` | 空 | mock 請求的共用密碼；在 production 或與 LINE 並存時啟用 mock 就必填，而且至少 16 個字元 |
| `TASK_LEASE` / `TASK_MAX_ATTEMPTS` / `RECONCILE_INTERVAL` | `3m` / `3` / `30s` | 任務租約、草擬重試上限、對帳週期 |
| `BUS_WORKERS` / `BUS_QUEUE_SIZE` / `BUS_MAX_ATTEMPTS` | `8` / `256` / `5` | in-process bus；`BUS_MAX_ATTEMPTS` 是含第一次在內的嘗試次數 |
| `AGENT_MAX_STEPS` | `8` | 單次草擬最多幾輪工具呼叫 |
| `APP_BIND` / `APP_PORT` / `POSTGRES_PORT` | `127.0.0.1` / `8080` / `5432` | 只給 `docker compose` 用：對外綁定的介面與埠，對 `make run` 沒有作用。`docker-compose.yml` 會把 `APP_BIND` 以 `ORG_AGENT_PUBLISHED_BIND` 的名字傳進容器，讓 app 知道埠有沒有對外公開（沒有 token 的 mock channel 對外公開時會在啟動日誌警告）。改了 `APP_PORT` 之後，`make demo`、`make chat-*` 要加上 `BASE_URL=http://localhost:<APP_PORT>` |

以下時間常數寫在 `internal/service`（`service.Config` 的預設值），目前沒有開成環境變數：

| 常數 | 預設 | 作用 |
| --- | --- | --- |
| `IncomingGrace` | `5m`（`LLM_TIMEOUT` × 重試次數需要更久時自動加長） | 已接收的事件多久沒處理完，reconciler 才再發一次；單次處理會在這之前 30 秒被中止 |
| `MaxIncomingDeliveries` | `5` | 同一個事件最多發出幾次，之後放棄並請對方重傳 |
| `InboxRetention` | `7d` | 已處理事件的保留時間（用於 Webhook 去重） |
| `DeliveryTimeout` + `MinDeliveryAttempts` | `10m` + `5` 輪 | 卡片或結案訊息連續送不出去時，從第一次失敗起超過時限**而且**滿 5 輪才放棄（一則 bus 訊息連同它的快速重試只算一輪，下一輪由 reconciler 在一個對帳週期後發起） |
| `FeedbackWindow` | `30m` | 只對「自己也能交辦工作」的承辦人（主管）有意義：點了「退回修改」之後多久內的下一則文字（沒有點名自己的下屬時）會被當成修改意見；再按一次「退回修改」會重新計時。一般承辦人在任務等待修改意見期間傳的文字，以及 LINE 退回輸入框送出的內容，一律視為修改意見，沒有時間限制 |
| `ConversationWindow` / `ConversationTurns` | `30m` / `8` 則 | 主管端對話紀錄帶給 LLM 的範圍 |
| `ConversationRetention` | `24h` | 對話紀錄的保留時間，之後每小時清除一次 |

---

## 測試

```bash
make test               # go test -race ./...（記憶體後端，不需要資料庫）
make test-integration   # 自動起一個 PostgreSQL 16 容器，用真實資料庫重跑全部測試
make test-dotenv-parity # 用本機的 Docker Compose 對照 .env 的讀法（需要 docker）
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

[`internal/app/e2e_resilience_test.go`](internal/app/e2e_resilience_test.go) 再補上「出事的時候」：

- 已接收但沒處理到的 Webhook 事件（bus 把訊息弄丟）→ reconciler 補做，而且只做一次
- 兩個任務核准同一個時段 → 第二個不會重複訂，退回重擬並附上新的卡片
- 助理追問「要交辦給誰？」→ 主管只回一個名字也接得上（對話紀錄）
- 承辦人的結案通知一直送不出去 → 老闆的結案回報仍然只送一次
- 交辦給沒有綁定聊天帳號的下屬 → 當下就拒絕並說明
- 草稿的備註與其他可行時段會出現在審批卡片上
- 通路的 Webhook 握手（例如 Slack `url_verification`）由 adapter 回應，不會被當成事件
- 沒有語音轉文字時婉拒語音；有的時候音檔真的經過 STT 再派工
- 示範資料隨著日期更新，不會因為服務開太久而查不到「上季」

[`internal/app/e2e_round3_test.go`](internal/app/e2e_round3_test.go) 與 [`e2e_shutdown_test.go`](internal/app/e2e_shutdown_test.go) 針對多副本與邊界情況（多副本的情境在 PostgreSQL 上會真的啟動第二個 App）：

- 主管端的 LLM 回得很慢 → 同一則訊息不會被處理兩次
- 另一個副本正在處理某則訊息時，佇列裡的另一份副本才輪到 → 直接丟棄：只回覆一次、只建立一個任務
- 佇列塞車超過重新派送的時間、期間又被重新派送了兩次 → 最早那一份輪到時照常處理，訊息不會被放棄
- 助理連續追問（交給誰？做什麼？）→ 最後只建立一個任務
- 主管在「等待修改意見」期間交辦新工作 → 建立新任務，並提醒還有一張卡片在等意見
- 兩個副本同時結案 → 老闆只收到一份結案回報
- 訊息裡夾了 NUL 字元 → 照常接收，不會讓資料庫回 500
- 核准後時段被占用而重擬 → 新卡片標示為「系統通知」，不會寫成承辦人的修改意見
- 關機時還有開著的長輪詢與請求 → 仍在 `SHUTDOWN_TIMEOUT` 內結束

[`internal/app/e2e_dialogue_test.go`](internal/app/e2e_dialogue_test.go) 與 [`e2e_line_test.go`](internal/app/e2e_line_test.go) 針對「人實際會怎麼用」：

- 主管沒講清楚要交給誰、只回一個名字補充 → 卡片與結案回報上的「交辦內容」仍是原本的要求（附上補充），不是只有一個名字
- 連續退回兩張卡片 → 系統講清楚下一則訊息會算在哪一張、另一張還在等
- 同一個資料庫連跑四次 Demo → 每次都排到會議；早上排滿後改提最接近的空檔，並在備註說明原因
- 句子裡順帶提到的同事（請假的人、會議的出席者）不會莫名收到任務；「謝謝」「好的」不會被當成交辦
- 沒有任務在等修改意見時，從退回輸入框送出的文字不會被當成新的交辦
- LINE：先傳語音、馬上再打字（一則或連續兩則）→ 真正的 LINE adapter（假的 LINE API 與較慢的語音轉文字）仍依序交給核心

[`internal/app/e2e_delivery_retry_test.go`](internal/app/e2e_delivery_retry_test.go) 與 [`e2e_report_test.go`](internal/app/e2e_report_test.go) 針對這些規則本身（使用真正的 in-process bus）：

- 審批卡片在一次短暫斷線中連續送不出去（bus 快速重試了好幾次）→ 只算一輪失敗；休眠 11 分鐘後再失敗一輪，任務仍在等待核准，網路恢復後卡片照常送達並完成流程
- 老闆的結案回報遇到同樣的情況 → 不會被放棄，網路恢復後恰好送出一份
- 每輪相隔一個對帳週期、持續失敗超過時限且滿 5 輪 → 才放棄卡片、任務失敗並回報老闆
- 按下「退回修改」後只回「好的」→ 不會被當成修改意見，系統再請承辦人輸入；接著輸入的「改成下週四早上」才是第 1 版的修改意見
- 先按「退回修改」、再從卡片帶著意見退回一次 → 意見被採用，不會被丟掉
- 主管同時是承辦人、另一張被退回的卡片已經超過 30 分鐘 → 系統不會承諾「下一則訊息會算在那一張」，而是提醒要再按一次「退回修改」
- 主管在 30 分鐘快到時只回「好的」→ 系統請她直接輸入修改意見，計時重新開始，之後輸入的內容仍然算修改意見
- 承辦人退回修改後完成的任務 → 老闆的結案回報帶有「修改紀錄」；一次就核准的任務沒有這一段

同一組測試在設定 `TEST_DATABASE_URL` 時會對真實 PostgreSQL 再跑一遍（各自使用隔離的 schema）。
儲存層另有一套共用的一致性測試（`storagetest`），確保記憶體與 PostgreSQL 兩種實作行為一致。
CI（GitHub Actions，`.github/workflows/ci.yml`）每次 push 都會跑 gofmt、`go vet`、對 PostgreSQL 16 的完整測試，以及 `docker build`。

---

## 部署到 Kubernetes

`deploy/k8s/` 提供一組 Kustomize manifests：

```bash
# 1. 建置並推送映像檔。每次建置都用新的 tag（例如 git commit）：
#    Deployment 是 imagePullPolicy: IfNotPresent，重複使用同一個 tag 的話，節點會繼續跑快取裡的舊版。
TAG=$(git rev-parse --short HEAD)
docker build -t ghcr.io/<your-org>/org-agent:$TAG .
docker push ghcr.io/<your-org>/org-agent:$TAG
(cd deploy/k8s && kustomize edit set image org-agent=ghcr.io/<your-org>/org-agent:$TAG)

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
- **優雅關閉**：收到 SIGTERM 後先讓 `/readyz` 回 503，再把 `SHUTDOWN_TIMEOUT`（預設 25s）依序分成三段，每一段的結束時間都從開始起算，所以正常情況下會在預算內結束（被取消的工作仍有最多 10 秒的收尾，極端情況可能略為超過，容器寬限時間多留的 15 秒就是為此）：
  HTTP 排空（預設 10s，進行中的請求做完，逾時的連線會被關閉）→ bus 排空（至少 5s，佇列與執行中的工作做完）→ 收尾（10s，還沒做完的工作被取消、釋放租約、存下已完成的草稿，最後關閉資料庫連線）。
  被取消的工作不會遺失：任務與事件都在資料庫裡，其他副本或下次啟動的 reconciler 會接手。
  Kubernetes 把 `preStop` 算在寬限時間內，所以 `preStop` sleep 5s + `SHUTDOWN_TIMEOUT=25s` + 緩衝 < `terminationGracePeriodSeconds=45`；`docker-compose.yml` 沒有 preStop，`stop_grace_period` 是 40s。
  `preStop` 用的是 Kubernetes 內建的 `sleep` 動作（映像檔沒有 shell），需要 **Kubernetes 1.30 以上**；較舊的叢集請拿掉 `preStop` 並把寬限時間相應調整。
- **所有副本的設定要一致**：`LLM_PROVIDER`、`LLM_TIMEOUT`、`LLM_MAX_RETRIES` 決定「一則訊息最久處理多久」（`IncomingGrace`），每個副本都用自己的值判斷別的副本是不是還在處理。
  用滾動更新調整這三項時，新舊副本會短暫並存；如果這段期間剛好有一則訊息處理得特別久（超過較短的那個時限），它可能被處理兩次（多一則重複的回覆；任務本身有去重）。
  要完全避免，請先縮成單一副本或改用 `Recreate` 策略再調整。
- **安全**：distroless static 映像檔、非 root（UID 65532）、唯讀根檔案系統、drop ALL capabilities、無 shell。
  映像檔沒有 shell 與 curl：Docker / docker compose 的健康檢查用二進位檔自帶的 `org-agent healthcheck` 子指令，Kubernetes 則直接用 `httpGet` 探針。
- **資料庫遷移**：啟動時自動執行（以 advisory lock 序列化，多副本同時啟動也安全）。

---

## 擴充指南

### 新增 Slack / Teams

路由與核心**完全不用改**：

1. 在 `internal/adapters/channel/slack/` 實作 `ports.ChannelAdapter`：
   - `Type()` 回傳 `domain.ChannelSlack`（常數已定義；Teams 為 `domain.ChannelTeams`）
   - `ParseWebhook`：驗證 `X-Slack-Signature`，把 message / `block_actions` 事件轉成 `domain.IncomingEvent`
     （按鈕的 `value` 直接放 `CardAction.Encode()` 的字串，收到時用 `domain.ParseCardAction` 還原）。
     每個事件都要帶平台給的穩定 ID（Slack 的 `event_id`），去重與當機後的重新派送都靠它。
   - 平台的握手請求（Slack 的 `url_verification` 要把 `challenge` 原樣回傳）：驗簽後回傳 `*ports.WebhookReply`，
     HTTP 層會照著寫回應，不需要為了它改路由。
   - `SendMessage`：把 `domain.ApprovalCard` 畫成 Block Kit（Teams 則是 Adaptive Card），純文字走 `chat.postMessage`。
     `msg.IdempotencyKey` 非空代表這則訊息可能被重送（審批卡片、結案回報）：平台有冪等機制就用，
     沒有的話在 adapter 內自行去重。
2. 在 `internal/config` 加上 `SLACK_SIGNING_SECRET`、`SLACK_BOT_TOKEN`，並一併更新兩條規則：「至少要啟用一個通路」的檢查，以及 mock channel 的預設值與必須設定 `MOCK_CHANNEL_TOKEN` 的條件（目前只看 LINE；Slack 的 Webhook 網址同樣是公開的）。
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
3. **務必標示 `ToolSpec.Mutating`**：唯讀工具註冊後就會提供給 EmployeeAgent；有副作用的工具不會給 agent 直接呼叫，只能以 `PlannedAction` 放進草稿、承辦人核准後由 Orchestrator 執行，維持 human-in-the-loop。
   目前草稿只會產生「建立會議」這一種動作；要讓 agent 提議其他有副作用的工具，還需要擴充 `ports.SubmitDraftArgs` 與 `internal/agent/employee.go` 的 `buildDraft`。

### 把 EventBus 換成 NATS / Kafka

實作 `ports.EventBus`（`Publish` / `Subscribe` / `Start` / `Close`）並在 `app.go` 替換即可。語意要求有三點：

- **at-least-once**；
- **同一個 key 依序處理**（`BusMessage.Key`：任務是 task id，收到的訊息是 `<channel>:<user>`，對應 partition key）；
- **處理中的訊息不可以被重送給另一個 consumer**：ack 逾時（JetStream 的 `AckWait`）必須大於單一 handler 的時限
  （`max(TASK_LEASE + 1m, IncomingGrace)`，預設 5 分鐘），否則同一份副本會被兩個 worker 同時處理。

Handler 本身是冪等的，所以處理完之後的重送無害。

### 接上真實的 CRM / 行事曆

實作 `ports.CRMGateway`、`ports.CalendarGateway`（例如 Salesforce、Google Calendar），在 `app.go` 換掉 mock 實作，
並設定 `SEED_DEMO_DATA=false`。`CreateMeeting` 必須支援冪等鍵（多數行事曆 API 可用自訂 event id 達成）。

---

## 已知限制與尚未驗證的部分

誠實列出，方便評估下一步。

**沒有實測過的部分**

- **真實的 LINE 平台與真實的 LLM／語音供應商都沒有實際呼叫過**（開發時沒有任何金鑰）。LINE adapter 依官方 SDK 與文件實作，
  Flex Message 有 golden test；LLM client 以假的 HTTP 伺服器逐項測試請求格式。供應商的行為（模型名稱、`reasoning_effort`、
  Gemini 的 thought signature 回傳位置、M4A 是否被接受）全部以 2026 年 12 月的官方文件為準。
  這正是 [`make preflight`](#demo-前自我檢查make-preflight) 存在的原因：**現場 Demo 前請一定要跑一次**，再照 [LINE Demo 步驟](#line-現場-demongrok--cloudflared)完整走一遍。
- **Kubernetes manifests 只做過 schema 驗證**（kustomize + kubeconform），沒有實際部署到叢集。

**設計上的取捨**

- **語音在 Webhook 請求內轉寫**（規格要求 `ParseWebhook` 負責語音轉文字）：語音訊息的回應時間會超過 LINE 建議的 2 秒（見 LINE Demo 的小提醒）；滾動更新時正在轉寫的語音可能被中斷，使用者需要重傳。
  同一位使用者「先語音、馬上再打字」時，LINE adapter 會讓後到的 Webhook 等前面的語音轉寫完再交給核心，轉寫期間連續打的幾則文字也會一則一則依序交出，順序不會顛倒
  （LINE 把好幾位使用者的事件放在同一個 Webhook 裡送來時，整個請求會一起等，其中沒有傳語音的人也會跟著慢幾秒，他們接下來的訊息也會排在這個請求後面，各自的順序不變）——但這個排隊只在同一個行程內有效：
  多副本時兩個 Webhook 可能落在不同副本，後打的字就可能先被處理。要徹底解決得把轉寫移到核心的 per-user 佇列裡做（adapter 只回報「有一則語音」並提供下載），這是往後值得做的重構。
- **同一個 Webhook 裡的多則語音共用一個轉寫時限**：LINE 一次送來好幾則語音時，第一則轉得慢，後面的可能收到「語音辨識暫時發生問題」，需要重傳。轉寫結果只快取在同一個行程內，重送到另一個副本會再轉寫一次（多一次費用）。
- **in-process bus 不持久**：已排入但尚未處理的訊息在行程崩潰時會從記憶體消失。東西不會丟——任務由 reconciler 在一個 `RECONCILE_INTERVAL` 後撿回來，
  收到但沒處理完的 Webhook 事件則在 5 分鐘後重新派送——但會有延遲。要更即時請換成 NATS / Kafka。
- **訊息是 at-least-once**：審批卡片、老闆的結案回報與承辦人的結案通知在極端情況（送出成功但來不及記錄就當機）都可能重送；在 LINE 上會被 `X-Line-Retry-Key` 擋下（24 小時內），
  其他通路要靠各自 adapter 的去重。
- **主管同時是承辦人時**：按下「退回修改」之後 30 分鐘內的下一則訊息會被當成修改意見，除非訊息裡點名了自己的下屬（那就視為新的交辦）。
  LINE 上從退回按鈕開啟的輸入框送出的內容一律視為修改意見；如果當下沒有任務在等修改意見（例如點的是已過期的卡片），會直接回覆「目前沒有任務在等您的修改意見，這則訊息沒有轉給助理。」，不會被當成新的交辦。
- **重擬期間補充的意見不會併入**：助理正在重擬時再傳訊息，系統會明講「這則不會併入，請等新卡片再退回」，不會默默吃掉。
- **客套話不算修改意見**：按下「退回修改」之後只回「好的」「收到了」「謝謝老闆」「ＯＫ」「👌」這類訊息，不會觸發重擬，系統會再請承辦人輸入要修改的地方（承辦人是主管時，30 分鐘的計時也會重新開始）。
  判斷方式是一份固定的詞表（`domain.IsCourtesy`），句尾的語助詞（了、啦、喔…）與全形英數不影響判斷；不在詞表裡的簡短回覆（例如「先這樣」「不用了」）仍會被當成修改意見並觸發重擬。
- **回答助理追問的下一則訊息一律當成補充**：助理問「要交給哪一位？」之後，主管的下一則訊息會併進原本的要求，卡片與結案回報的「交辦內容」顯示為「原本的要求（補充：…）」。
  如果主管沒有回答、而是整句重打一次，交辦內容就會同時出現兩句話（任務本身照常建立，只有顯示的文字重複）。
- **會議時段的檢查不是原子操作**：建立會議前會重查行事曆，但兩個任務在同一毫秒核准同一個時段時仍可能都通過。真實的行事曆 API 要靠它自己的衝突檢查。
- **Mock CRM / 行事曆**：資料存在 `mock_quotes`、`mock_meetings`，僅供 Demo。
- **權限模型刻意簡化**：只有「主管可交辦給下屬」「只有承辦人能核准自己的任務」兩條規則。
- **離線假模型不代表真實模型的表現**：`LLM_PROVIDER=mock` 是規則式的，只認得 Demo 劇本這類句型。
- **LINE 推播額度**：審批卡片、結案回報與承辦人的結案通知屬於 push message（一個任務至少 3 則），受官方帳號方案的每月則數限制。

---

## 疑難排解

| 症狀 | 檢查 |
| --- | --- |
| LINE Console 按 Verify 失敗 | 隧道是否還活著？URL 結尾是 `/webhooks/line` 嗎？`curl https://<隧道>/readyz` 的 `channels` 有沒有 `line`（沒有代表 secret / token 沒填） |
| Webhook 回 401 | `LINE_CHANNEL_SECRET` 填錯（注意不是 access token） |
| Bot 回覆「尚未綁定」 | `SEED_BOSS_LINE_ID` / `SEED_STAFF_LINE_ID` 沒填或填成加好友用的 ID；填好後要重啟 app |
| 同時收到罐頭訊息 | Official Account Manager 的「自動回應訊息」沒關 |
| 老闆收到回覆但小明沒收到卡片 | `make logs` 看 `task_id` 的錯誤：常見是 LLM 金鑰／模型名稱錯誤，或小明的帳號沒加 Bot 好友（push 會失敗） |
| 傳語音得到「尚未開放語音辨識」 | `STT_MODEL` 是空的、`STT_MODE=off`，或供應商拒絕了這個請求（模型名稱、金鑰、音檔格式）。看啟動日誌的 `speech-to-text` 那幾行，並執行 `make preflight`——它會用一段 M4A 樣本實際轉寫一次並印出供應商的錯誤訊息 |
| 傳語音得到「語音辨識暫時發生問題」 | 供應商逾時、限流（429）或 5xx，稍後再試；持續發生請看 `make logs` |
| 老闆交辦後助理沒有任何動作，日誌有 LLM 400 | 模型不接受某個參數：OpenAI GPT-6 系列要 `LLM_REASONING_EFFORT=none`，舊模型則要把它留空；`make preflight` 會指出是哪一種 |
| 啟動時出現 `invalid .env file: .env:N: …` | `.env` 第 N 行的格式有誤（訊息不會印出該行內容）：每行一個 `KEY=VALUE`；值裡有 `$`、反斜線或雙引號時用單引號包起來（值本身含單引號或以反斜線結尾時無法這樣寫）；值留空時同一行不要加說明。現場來不及修時，`make run-offline` 仍然可以啟動（命令列或環境變數另外指定了對外的 `HTTP_ADDR` 時除外，見下一列） |
| `make run-offline` 停在 `… the mock channel does not start on <位址> without a token` | 命令列或環境變數指定了對外的 `HTTP_ADDR`，而 `.env` 讀不懂或它的 `MOCK_CHANNEL_TOKEN` 無效，所以 token 用不上：它不會在沒有 token 的情況下對外開放。拿掉命令列的 `HTTP_ADDR`（或 `unset HTTP_ADDR`，改聽 `127.0.0.1:8080`）、在命令列加上 `MOCK_CHANNEL_TOKEN=…`，或修好 `.env` |
| 容器啟動時出現 `X starts with "#"` | 值留空的那一行後面接了說明（`X=   # 說明`），Docker Compose 會把說明當成值：把說明移到上一行。設定值本身不能以 `#` 開頭 |
| `make demo` 說「無法連線」但 `docker compose ps` 顯示 app 是 healthy | 改過 `APP_PORT`：加上 `BASE_URL=http://localhost:<APP_PORT>` |
| `/readyz` 回 503 | 資料庫連不上；`docker compose ps` 確認 postgres 為 healthy |
| mock 請求（`make demo`、`make chat-*`）回 404 | mock channel 沒有啟用：設定了 LINE 或 `APP_ENV=production` 時預設關閉。要離線展示請用 `make run-offline`；要與 LINE 並存請設 `MOCK_CHANNEL_ENABLED=true` 和 `MOCK_CHANNEL_TOKEN` |
| mock 請求回 401 | `MOCK_CHANNEL_TOKEN` 不一致：mockcli 會讀目前目錄的 `.env`，確認它和伺服器用的是同一份 |
| 「下週三」算錯日 | 確認 `APP_TIMEZONE`；日期一律以該時區的「今天」為基準 |

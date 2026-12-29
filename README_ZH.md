# go-mcp-starter

[English](README.md) | **简体中文**

基于官方 [`github.com/modelcontextprotocol/go-sdk`](https://github.com/modelcontextprotocol/go-sdk) 构建的**生产级 Go Model Context Protocol (MCP) 服务端启动模板**。

> 开箱即用地交付安全、可观测、可水平扩展的 Go MCP 服务端——内置双传输模式（Stdio 与 Streamable HTTP）、恒定时间 Bearer 鉴权、Panic 恢复、防密钥泄漏的结构化日志、多层只读 PostgreSQL 查询、防 SSRF 的 REST 代理以及 30 秒 Docker Compose 演示环境。

---

## 核心特性

- **双传输模式（Stdio + Streamable HTTP）**：原生支持通过 `stdin`/`stdout` 对接本地桌面端/IDE 客户端，也支持基于官方 SDK 的 Streamable HTTP 传输（`/mcp`，默认无状态以支持水平扩展），并附带免鉴权的 `GET /healthz` 健康检查探针。
- **恒定时间 Bearer 鉴权**：使用定长 SHA-256 与 `crypto/subtle.ConstantTimeCompare` 保护 `/mcp` 端点，遵循 RFC 9110 大小写不敏感的 `Bearer` 方案并拒绝重复的 `Authorization` 请求头；鉴权失败时返回 `401 Unauthorized` 及 `WWW-Authenticate: Bearer`，且在未配置令牌启动 HTTP 模式时输出明确的警告日志。
- **生产级中间件与 Panic 安全防护**：
  - **双层 Panic 恢复**：HTTP 层（`RecoveryMiddleware`，返回通用 `500` JSON）与 MCP 协议层（`AddReceivingMiddleware`，在 Stdio 与 Streamable HTTP 模式下均返回脱敏后的 JSON-RPC `-32603` 内部错误）均会捕获处理器 Panic，并通过 `slog` 将堆栈信息输出至 `stderr`，避免泄漏内部细节。
  - **防密钥泄漏的请求日志**：以 JSON 格式向 `stderr` 记录 `method`、`path`、`status`、`duration_ms` 与 `remote_addr`，绝不记录 `Authorization`、Cookie、API 密钥或查询字符串；同时保留 `http.Flusher` / `http.ResponseController` 能力以支持 SSE 流式响应。
- **多层只读 PostgreSQL 查询（`query_postgres`）**：基于 `pgx/v5/stdlib` 的按需启用工具，结合 DSN 协议加固（拦截 `simple_protocol` 与禁用的 `standard_conforming_strings`）、词法级 SQL 校验、`sql.TxOptions{ReadOnly: true}` 只读事务、查询超时控制、行数与结果字节上限（默认 4 MiB），以及 Docker Compose 中的最小权限数据库角色隔离。
- **防 SSRF 的 REST API 代理（`call_rest_api`）**：按需启用的出站 HTTP(S) 工具，强制执行严格的主机白名单、防代理绕过、自定义 `DialContext` 拦截私网/链路本地/回环/CGNAT/NAT64 IP、DNS 重绑定防御、重定向白名单二次校验、响应体大小上限，以及针对瞬时 `GET` 失败的单次退避重试。
- **优雅停机与容器加固**：合理的 HTTP 超时配置（`ReadHeaderTimeout`、`IdleTimeout`，面向 SSE 不设限的 `WriteTimeout`）、干净的 `SIGINT`/`SIGTERM` 排空流程（通过 `RegisterOnShutdown` 关闭活跃的有状态 MCP SSE 会话、排空 HTTP 服务、关闭 PostgreSQL 连接池，并设置 `stop_grace_period: 15s`），以及基于非 root Alpine 多阶段构建并内置 `HEALTHCHECK` 的精简 Dockerfile。

---

## 架构设计

### 系统总览

```mermaid
flowchart LR
    subgraph Clients["MCP 客户端"]
        IDE["Cursor / Claude Desktop<br/>(Stdio 或 HTTP)"]
        APP["远程 Agent / 网关<br/>(Streamable HTTP + Bearer)"]
    end

    subgraph Server["go-mcp-starter (Go 1.26 + 官方 MCP Go SDK)"]
        direction TB
        STDIO["Stdio 传输层<br/>(基于 stdin/stdout 的 JSON-RPC)"]

        subgraph HTTP["Streamable HTTP 服务 (127.0.0.1:8080)"]
            LOG["RequestLoggingMiddleware<br/>(JSON 输出至 stderr，零密钥泄漏)"]
            REC["RecoveryMiddleware<br/>(堆栈输出至 stderr，返回通用 500)"]
            HEALTH["GET /healthz<br/>(免鉴权健康探针)"]
            AUTH["BearerAuthMiddleware<br/>(RFC 9110 Bearer + SHA-256 恒定时间比对)"]
            MCPH["StreamableHTTPHandler<br/>(POST/GET /mcp，默认无状态)"]
            LOG --> REC
            REC --> HEALTH
            REC --> AUTH --> MCPH
        end

        CORE["MCP 服务核心<br/>(Panic 恢复 + CLI 参数 > 环境变量 > 默认值)"]

        subgraph Tools["已注册工具"]
            T1["health_check<br/>(始终启用)"]
            T2["query_postgres<br/>(SQL 守卫 + ReadOnly 事务 + 行数/字节/超时上限)"]
            T3["call_rest_api<br/>(主机白名单 + 防 SSRF DialContext)"]
        end

        STDIO --> CORE
        MCPH --> CORE
        CORE --> T1
        CORE --> T2
        CORE --> T3
    end

    subgraph External["下游依赖 (按需启用)"]
        PG[("PostgreSQL<br/>(mcp_readonly 角色)")]
        API["白名单 REST API<br/>(例如 api.github.com)"]
    end

    IDE -.->|"Stdio"| STDIO
    IDE -.->|"HTTP"| LOG
    APP -->|"HTTPS / HTTP"| LOG
    T2 -->|"pgx/v5 ReadOnly 事务"| PG
    T3 -->|"经校验的公网 IP"| API
```

### 端到端请求流

Streamable HTTP `POST /mcp`（`tools/call`）从客户端发起请求，经由 HTTP 中间件、恒定时间 Bearer 鉴权、MCP 协议层 Panic 恢复、工具执行到脱敏 `stderr` 日志输出的完整生命周期：

```mermaid
sequenceDiagram
    autonumber
    participant Client as MCP 客户端
    participant Log as RequestLogging<br/>Middleware
    participant Rec as Recovery<br/>Middleware
    participant Auth as BearerAuth<br/>Middleware
    participant HTTP as StreamableHTTP<br/>Handler
    participant MCP as MCP Receiving<br/>Middleware
    participant Tool as 工具处理器
    participant Down as 下游依赖

    Client->>Log: POST /mcp<br/>(Bearer 令牌, tools/call)
    Log->>Rec: 包装 statusResponseWriter<br/>(保留 Flusher 能力)
    Rec->>Auth: 防护 HTTP Panic<br/>(堆栈写 stderr，返回 500 JSON)
    Auth->>Auth: 校验单一 Bearer 请求头 +<br/>SHA-256 恒定时间比对

    alt 缺失或无效的 Bearer 令牌
        Auth-->>Log: 401 Unauthorized<br/>(WWW-Authenticate Bearer)
        Note over Log: 向 stderr 输出脱敏 JSON 日志<br/>(不含请求头、令牌或查询参数)
        Log-->>Client: 401 Unauthorized JSON
    else 有效的 Bearer 令牌
        Auth->>HTTP: 转发已鉴权的 POST /mcp
        HTTP->>MCP: 路由 JSON-RPC tools/call<br/>(默认无状态)
        MCP->>Tool: 调用工具并启用协议层 Panic 恢复<br/>(Panic 时返回 -32603)

        alt query_postgres
            Tool->>Down: 校验 SQL + 开启只读事务 BeginTx(ReadOnly)<br/>访问 PostgreSQL
            Down-->>Tool: 在超时、max_rows 与 4 MiB 上限内返回行<br/>(截断时提前取消查询并执行 Rollback)
        else call_rest_api
            Tool->>Down: 白名单校验 + 防 SSRF DialContext<br/>请求白名单 REST API
            Down-->>Tool: 经重定向校验、LimitReader 限流<br/>及至多 1 次 GET 重试返回响应
        end

        Tool-->>MCP: 结构化 JSON 输出
        MCP-->>HTTP: JSON-RPC 结果<br/>(或脱敏的 -32603 错误)
        HTTP-->>Log: HTTP 200 结构化 JSON
        Note over Log: 向 stderr 输出脱敏 JSON 日志<br/>(method, path, status,<br/>duration_ms, remote_addr)
        Log-->>Client: HTTP 200 结构化 JSON
    end
```

---

## 30 秒快速上手（Docker Compose）

一键启动带初始化演示数据（`customers` 和 `orders` 表以及最小权限的 `mcp_readonly` 角色）的 PostgreSQL 数据库，以及运行在 Streamable HTTP 模式下的 `go-mcp-starter`（默认启用 Bearer 鉴权、`query_postgres` 和 `call_rest_api`）：

```bash
# 1. （可选）复制并按需修改环境变量配置
cp .env.example .env

# 2. 构建并启动 PostgreSQL 与 go-mcp-starter
docker compose up -d --build

# 3. 验证服务健康状态（免鉴权）
curl -s http://127.0.0.1:8080/healthz
# {"status":"ok","service":"go-mcp-starter","version":"0.1.0","timestamp":"..."}
```

向 `/mcp` 发送带鉴权的 MCP JSON-RPC `tools/list` 请求：

```bash
curl -sS -X POST http://127.0.0.1:8080/mcp \
  -H "Authorization: Bearer demo-dev-token-change-me" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'
```

通过 `query_postgres` 对演示数据表执行只读 SQL 查询：

```bash
curl -sS -X POST http://127.0.0.1:8080/mcp \
  -H "Authorization: Bearer demo-dev-token-change-me" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{
    "jsonrpc": "2.0",
    "id": 2,
    "method": "tools/call",
    "params": {
      "name": "query_postgres",
      "arguments": {
        "sql": "SELECT c.name, c.tier, COUNT(o.id) AS order_count, SUM(o.amount_cents) AS total_cents FROM customers c JOIN orders o ON o.customer_id = c.id GROUP BY c.id ORDER BY total_cents DESC",
        "max_rows": 10
      }
    }
  }'
```

体验结束后停止并清理演示环境：

```bash
docker compose down
# 如需一并移除演示用 PostgreSQL 数据卷，请追加 -v：docker compose down -v
```

---

## 接入 Cursor 与 Claude Desktop

[`examples/`](examples/) 目录下提供了开箱即用的客户端配置示例：

### 方式 A：Streamable HTTP（推荐用于 Docker Compose / 远程部署）

将 [`examples/mcp.http.json`](examples/mcp.http.json) 复制到 Cursor（`.cursor/mcp.json` 或全局 Cursor MCP 配置）或其他 MCP HTTP 客户端中：

```json
{
  "mcpServers": {
    "go-mcp-starter-http": {
      "type": "http",
      "url": "http://127.0.0.1:8080/mcp",
      "headers": {
        "Authorization": "Bearer demo-dev-token-change-me"
      }
    }
  }
}
```

### 方式 B：本地 Stdio 二进制（Cursor 与 Claude Desktop）

1. 构建本地可执行文件：
   ```bash
   make build
   ```
2. 将 [`examples/mcp.stdio.json`](examples/mcp.stdio.json) 复制到 Claude Desktop（macOS 位于 `~/Library/Application Support/Claude/claude_desktop_config.json`，Windows 位于 `%APPDATA%\Claude\claude_desktop_config.json`）或 Cursor（`.cursor/mcp.json`），并将 `"command"` 更新为二进制文件的绝对路径：

```json
{
  "mcpServers": {
    "go-mcp-starter": {
      "command": "/absolute/path/to/go-mcp-starter/bin/go-mcp-starter",
      "args": [
        "--transport",
        "stdio"
      ],
      "env": {
        "MCP_LOG_LEVEL": "info",
        "MCP_POSTGRES_DSN": "postgres://mcp_readonly:mcp_readonly_pass@127.0.0.1:5432/demo_shop?sslmode=disable",
        "MCP_PG_MAX_ROWS": "100",
        "MCP_PG_MAX_RESULT_BYTES": "4194304",
        "MCP_PG_QUERY_TIMEOUT": "5s",
        "MCP_ALLOWED_HOSTS": "api.github.com,httpbin.org",
        "MCP_HTTP_TIMEOUT": "10s",
        "MCP_HTTP_MAX_BODY_BYTES": "1048576"
      }
    }
  }
}
```

> **提示**：将 `MCP_POSTGRES_DSN` 和 `MCP_ALLOWED_HOSTS` 留空即可零外部依赖启动服务端，此时仅注册 `health_check` 工具。

---

## 配置参考

配置优先级严格确定：**CLI 参数 > 环境变量 > 内置默认值**。

| 环境变量 | CLI 参数 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `MCP_TRANSPORT` | `--transport` | `stdio` | 传输模式：`stdio` 或 `http` |
| `MCP_ADDR` | `--addr` | `127.0.0.1:8080` | 当 `MCP_TRANSPORT=http` 时的 TCP 监听地址（默认仅绑定回环地址；容器或公网部署请配合 `MCP_AUTH_TOKEN` 设置为 `:8080`） |
| `MCP_AUTH_TOKEN` | `--auth-token` | *（空）* | `http` 模式下访问 `/mcp` 所需的可选 Bearer 令牌 |
| `MCP_STATELESS` | `--stateless` | `true` | 以无状态模式运行 Streamable HTTP，便于容器水平扩展 |
| `MCP_LOG_LEVEL` | `--log-level` | `info` | 输出到 `stderr` 的结构化 JSON 日志级别：`debug`、`info`、`warn`、`error` |
| `MCP_POSTGRES_DSN` | `--postgres-dsn` | *（空）* | PostgreSQL 连接字符串；非空时自动启用 `query_postgres` |
| `MCP_PG_MAX_ROWS` | `--pg-max-rows` | `100` | `query_postgres` 允许返回的最大行数（`1`–`1000`） |
| `MCP_PG_MAX_RESULT_BYTES` | `--pg-max-result-bytes` | `4194304` | `query_postgres` 允许返回的最大序列化结果字节数（`1`–`16777216`，默认 4 MiB） |
| `MCP_PG_QUERY_TIMEOUT` | `--pg-query-timeout` | `5s` | `query_postgres` 查询执行超时时间 |
| `MCP_ALLOWED_HOSTS` | `--allowed-hosts` | *（空）* | 逗号分隔的主机名或 `host:port` 白名单（例如 `api.github.com,httpbin.org`）；非空时自动启用 `call_rest_api` |
| `MCP_HTTP_TIMEOUT` | `--http-timeout` | `10s` | `call_rest_api` 单次请求总超时时间 |
| `MCP_HTTP_MAX_BODY_BYTES` | `--http-max-body-bytes` | `1048576` | `call_rest_api` 允许读取的最大响应体字节数（`1`–`10485760`，默认 1 MiB） |

Docker Compose 还会从 `.env` 读取 `POSTGRES_USER`、`POSTGRES_PASSWORD`、`POSTGRES_DB` 与 `MCP_PORT`（详见 [`.env.example`](.env.example)）。

---

## 内置工具

### 1. `health_check` *（始终注册）*

验证服务端存活状态并返回结构化元数据（`status`、`service`、`version`、UTC RFC3339 格式的 `timestamp` 以及可选的 `echo`）。

### 2. `query_postgres` *（配置 `MCP_POSTGRES_DSN` 后启用）*

执行只读 SQL 查询，并返回结构化的列名、数据行、行数、截断标记与执行耗时。

```json
// 请求参数
{
  "sql": "SELECT id, name, tier FROM customers WHERE tier = 'enterprise' ORDER BY id",
  "max_rows": 25
}

// 结构化输出
{
  "columns": ["id", "name", "tier"],
  "rows": [
    { "id": 1, "name": "Alice Chen", "tier": "enterprise" },
    { "id": 3, "name": "Carol Okafor", "tier": "enterprise" }
  ],
  "row_count": 2,
  "truncated": false,
  "duration_ms": 3
}
```

### 3. `call_rest_api` *（配置 `MCP_ALLOWED_HOSTS` 后启用）*

严格向白名单内的外部主机代理转发 `GET`、`POST`、`PUT`、`PATCH` 或 `DELETE` 请求。

```json
// 请求参数
{
  "method": "GET",
  "url": "https://api.github.com/repos/modelcontextprotocol/go-sdk",
  "headers": {
    "Accept": "application/vnd.github+json",
    "User-Agent": "go-mcp-starter"
  }
}

// 结构化输出
{
  "status_code": 200,
  "content_type": "application/json; charset=utf-8",
  "body": "{\"full_name\":\"modelcontextprotocol/go-sdk\"}",
  "truncated": false,
  "duration_ms": 142
}
```

---

## 安全设计

### 纵深防御安全链路

`query_postgres` 与 `call_rest_api` 各自强制执行的并行请求加固管道：

```mermaid
flowchart TB
    subgraph PG["query_postgres — 四层只读防护"]
        direction TB
        PG_IN(["SQL 输入"])
        PG1["DSN 与 SQL 预检<br/>拦截 simple_protocol，限制 64 KiB 与 NUL 字节"]
        PG2["第 1 层：词法级 SQL 校验器<br/>剥离注释与美元引号字符串<br/>拦截多语句、写操作关键字、<br/>危险函数及行锁子句"]
        PG3["第 2 层：只读事务<br/>sql.TxOptions{ReadOnly: true}<br/>始终 defer tx.Rollback()"]
        PG4["第 3 层：超时、行数与字节上限<br/>context.WithTimeout、max_rows 与 4 MiB 上限<br/>触发截断时提前取消查询"]
        PG5[("第 4 层：mcp_readonly 数据库角色<br/>最小权限仅授予 SELECT")]
        PG_ERR["拒绝查询<br/>返回错误 + stderr warn 日志"]

        PG_IN --> PG1
        PG1 -->|"通过"| PG2
        PG1 -->|"失败"| PG_ERR
        PG2 -->|"SELECT / WITH / EXPLAIN"| PG3
        PG2 -->|"拦截"| PG_ERR
        PG3 --> PG4 --> PG5
    end

    subgraph REST["call_rest_api — 防 SSRF 防护"]
        direction TB
        REST_IN(["HTTP 请求输入"])
        R1["方法、请求头、协议与主机白名单<br/>仅允许 GET/POST/PUT/PATCH/DELETE 与 http/https<br/>禁止 userinfo 或覆写 Host<br/>强制 MCP_ALLOWED_HOSTS 且 Proxy: nil"]
        R2["自定义 DialContext DNS 与受限 IP 过滤<br/>拦截回环、私网、链路本地、<br/>CGNAT、NAT64、6to4、Teredo、<br/>带区域 ID 的 IPv6 及保留网段"]
        R3["直连经校验的 IP<br/>直接连接校验通过的目标 IP<br/>缓解 DNS 重绑定攻击"]
        R4["重定向二次校验与请求头剥离<br/>最多 10 跳，重新校验白名单<br/>拦截 HTTPS 降级至 HTTP<br/>跨源跳转剥离鉴权头与 Cookie"]
        R5["io.LimitReader 上限与单次 GET 重试<br/>响应体上限最高 10 MiB<br/>网络错误或 502/503/504 时 GET 重试 1 次"]
        REST_ERR["拦截请求<br/>返回错误；对 SSRF/重定向记录 warn 日志"]

        REST_IN --> R1
        R1 -->|"放行"| R2
        R1 -->|"拒绝"| REST_ERR
        R2 -->|"仅公网 IP"| R3
        R2 -->|"受限 IP"| REST_ERR
        R3 --> R4
        R4 -->|"放行"| R5
        R4 -->|"拦截"| REST_ERR
    end
```

### 安全控制措施

1. **鉴权与传输层规范**
   - HTTP 模式默认仅绑定回环地址（`127.0.0.1:8080`），防止意外暴露到局域网或公网；容器与公网部署应显式设置 `MCP_ADDR=:8080` 并配置 `MCP_AUTH_TOKEN`。
   - `/mcp` 的 Bearer 校验遵循 RFC 9110 大小写不敏感的 `Bearer` 方案，对令牌的 SHA-256 摘要使用 `crypto/subtle.ConstantTimeCompare` 比对（同时消除内容与长度的时序侧信道），并拒绝重复的 `Authorization` 请求头。
   - `GET /healthz` 保持免鉴权以适配 Kubernetes/Docker 探针，仅暴露非敏感的存活元数据。
   - 通过 `ReadHeaderTimeout`（10s）与 `IdleTimeout`（120s）缓解慢速攻击与空闲连接耗尽问题，同时保持 `WriteTimeout` 不设限以避免长连接 SSE 流被提前中断；优雅停机时通过 `RegisterOnShutdown` 关闭活跃的 MCP 会话，确保有状态 SSE 流能够干净退出。
2. **Panic 防护与防密钥泄漏的可观测性**
   - 所有日志均通过 `log/slog` 以 JSON 格式写入 `stderr`，确保绝不污染 `stdout` 上的 Stdio JSON-RPC 数据帧。
   - `RequestLoggingMiddleware` 绝不记录请求头（`Authorization`、`Cookie`、`X-API-Key`）、查询参数或请求体。
   - HTTP `RecoveryMiddleware` 仅将完整堆栈输出到 `stderr`，并向客户端返回通用的 `{"error":"internal server error"}` HTTP 500 响应。
   - MCP 接收中间件（`AddReceivingMiddleware`）在 Stdio 与 Streamable HTTP 两种模式下均包裹每个 MCP 请求与工具处理器：捕获 Panic 后将 `method` 与堆栈输出到 `stderr`，并返回脱敏后的 JSON-RPC `-32603` 内部错误，既不导致进程崩溃，也不泄漏堆栈信息。
3. **PostgreSQL 只读纵深防御（`query_postgres`）**
   - **第 1 层 —— DSN 协议与词法级 SQL 校验器**：拒绝 DSN 中的 `default_query_exec_mode=simple_protocol` 以及禁用的 `standard_conforming_strings`（保持 PostgreSQL 扩展协议的单语句约束有效）；剥离 `--` 单行注释与嵌套 `/* ... */` 块注释，同时正确识别 `'...'`、`E'...'`、`$$...$$` / `$tag$...$tag$` 美元引号字面量（与 PostgreSQL 词法规则对齐）以及 `"..."` 标识符；拦截 NUL 字节、Unicode 转义标识符（`U&"..."`）、分号拼接的多语句、行锁子句（`FOR SHARE`/`FOR KEY SHARE`）及危险的服务端/管理/动态 SQL 函数（`pg_read_file`、`lo_*`、`dblink*`、`pg_terminate_backend`、`query_to_xml*`、`set_config`、咨询锁）；仅放行 `SELECT`、`WITH ... SELECT` 或 `EXPLAIN SELECT/WITH`；拦截语句中任意位置（包括可写 CTE）的写/DDL/DCL 关键字（`INSERT`、`UPDATE`、`DELETE`、`DROP`、`ALTER`、`CREATE`、`TRUNCATE`、`GRANT`、`REVOKE`、`COPY`、`CALL`、`DO`、`MERGE`、`INTO`）。
   - **第 2 层 —— 只读事务**：每条查询均在 `sql.TxOptions{ReadOnly: true}` 事务内执行，并在结束后使用独立的事务上下文回滚，确保触发截断提前取消查询时不会中断 `tx.Rollback()`。
   - **第 3 层 —— 资源上限**：强制执行 `context.WithTimeout`（`MCP_PG_QUERY_TIMEOUT`）、SQL 长度上限（`64 KiB`）、扫描行数上限（`MCP_PG_MAX_ROWS`）以及序列化结果总字节数上限（`MCP_PG_MAX_RESULT_BYTES`，默认 4 MiB，最高 16 MiB），防止单列超大字段引发 OOM。
   - **第 4 层 —— 数据库角色隔离**：附带的 `examples/init.sql` 会初始化专用的 `mcp_readonly` 角色，仅授予 `SELECT` 权限。
4. **防 SSRF 保护（`call_rest_api`）**
   - 仅允许不带 URL userinfo 的 `http` 和 `https` 协议，严格校验 `MCP_ALLOWED_HOSTS`（并禁止覆写 `Host`、`Content-Length`、`Transfer-Encoding` 或传入非法请求头）。
   - 禁用环境变量 HTTP 代理（`Proxy: nil`），防止代理配置绕过 SSRF 检查。
   - 自定义 `DialContext` 执行 DNS 解析，拦截回环地址、RFC1918 私网、链路本地（`169.254.0.0/16` 云元数据地址）、CGNAT（`100.64.0.0/10`）、NAT64（`64:ff9b::/96`、`64:ff9b:1::/48`）、6to4（`2002::/16`）、Teredo（`2001::/23`）、IPv4 映射/转换 IPv6、带区域 ID 的 IPv6、组播、未指定地址、文档/基准测试及保留网段，并直连经校验的目标 IP 以缓解 DNS 重绑定攻击。
   - 对每一跳 HTTP 重定向目标重新校验协议与主机白名单（上限 10 跳），阻止 `https` → `http` 降级，并在跨源跳转时剥离敏感请求头（`Authorization`、`Proxy-Authorization`、`Cookie`、`X-API-Key` 等）。
   - 通过 `io.LimitReader` 限制响应体读取大小（`MCP_HTTP_MAX_BODY_BYTES`，最高 10 MiB）以防 OOM，并针对瞬时网络错误或 `502`/`503`/`504` 对 `GET` 请求至多执行 1 次重试。
5. **容器运行时加固**
   - 多阶段 `Dockerfile` 构建静态 `CGO_ENABLED=0` 二进制（`-trimpath -ldflags="-s -w"`），运行于 `alpine:3.21` 的专用非 root 用户（`10001:10001`）下。
   - `docker-compose.yml` 进一步启用 `read_only: true`、`cap_drop: [ALL]`、`no-new-privileges:true` 与 `stop_grace_period: 15s`，并将演示端口绑定至 `127.0.0.1`。

---

## 本地开发与测试

### 环境要求

- Go **1.26+**（如调整 `go.mod`，可使用 Go 1.24+）
- Docker 与 Docker Compose *（可选，用于容器化演示）*

### 常用命令（`Makefile`）

```bash
make help          # 列出所有可用目标
make vet           # 运行 go vet ./...
make test          # 运行 go test -v -race ./...
make build         # 构建二进制至 bin/go-mcp-starter
make run-stdio     # 以 Stdio 模式在本地运行
make run-http      # 以 Streamable HTTP 模式在本地运行 (127.0.0.1:8080)
make docker-build  # 构建生产多阶段 Docker 镜像
make up            # 通过 Docker Compose 启动 PostgreSQL 与 HTTP MCP 服务
make down          # 停止 Docker Compose 服务栈
make clean         # 清理 bin/ 构建产物
```

### 直接运行 Go 命令

```bash
go vet ./...
go test -v -race ./...
go build -o bin/go-mcp-starter ./cmd/server
```

所有单元测试与端到端测试均可完全离线运行，无需真实的 PostgreSQL 实例或外部网络访问。

---

## 项目结构

```text
.
├── cmd/
│   └── server/
│       └── main.go                  # CLI 入口、资源生命周期与信号处理
├── internal/
│   ├── config/
│   │   ├── config.go                # 统一的 CLI 参数与环境变量配置加载器
│   │   └── config_test.go           # 优先级与校验测试
│   ├── server/
│   │   ├── server.go                # MCP 服务端初始化与按需工具注册
│   │   └── server_test.go           # 内存态 MCP 客户端/服务端集成测试
│   ├── tools/
│   │   ├── postgres.go              # 多层只读 PostgreSQL 查询工具
│   │   ├── postgres_test.go         # SQL 守卫、只读事务、截断与超时测试
│   │   ├── rest.go                  # 带白名单与防 SSRF 保护的 REST API 代理工具
│   │   ├── rest_internal_test.go    # 内部重定向降级与 URL 脱敏测试
│   │   └── rest_test.go             # 白名单、SSRF、重定向、字节上限、重试与超时测试
│   └── transport/
│       ├── auth.go                  # 恒定时间 Bearer 令牌中间件
│       ├── auth_test.go             # 鉴权中间件测试
│       ├── middleware.go            # Panic 恢复与防密钥泄漏请求日志中间件
│       ├── middleware_test.go       # Panic 恢复、日志脱敏与 SSE Flusher 测试
│       ├── http.go                  # Streamable HTTP 处理器、/healthz 与优雅停机服务
│       └── http_test.go             # HTTP 单元测试与 Streamable HTTP 端到端测试
├── examples/
│   ├── init.sql                     # 演示用 customers/orders 表结构、初始化数据与 mcp_readonly 角色
│   ├── mcp.http.json                # 开箱即用的 Cursor / HTTP MCP 客户端配置
│   └── mcp.stdio.json               # 开箱即用的 Cursor / Claude Desktop Stdio 配置
├── Dockerfile                       # 基于非 root Alpine 的静态 Go 多阶段构建与 HEALTHCHECK
├── .dockerignore                    # 精简 Docker 构建上下文规则
├── docker-compose.yml               # 一键启动 PostgreSQL 与 HTTP MCP 服务的演示栈
├── .env.example                     # 带注释的环境变量模板
├── Makefile                         # 构建、测试、静态检查与 Docker Compose 开发工作流
├── README.md
└── README_ZH.md
```

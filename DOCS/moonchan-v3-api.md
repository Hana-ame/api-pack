# Moonchan (Shijima) API v3 设计手册

本文档定义 `internal/service/moonchan/v3`（原 `shijima`）的 RESTful 接口规范、安全模型、Agent MCP 魔法接口、OpenAI 兼容流控网关、低 CPU 性能架构以及从 v2 迁移到 v3 的对照指南。v3 复用现有 MariaDB 表结构（`thread`、`board`、`reactions_alt`、`bot`）与 SQLite `cover.db`，无需破坏性表结构迁移，可与 `/api/v2` 并行运行。

## 1. 设计目标与 v2 核心问题对照

| 维度 | v2 现状 | v3 改进方案 |
| :--- | :--- | :--- |
| 身份签发 | `GET /api/v2/cookie?id=任意值` 允许伪造任意用户 ID | `POST /api/v3/sessions` 强制服务端随机生成 ID，HMAC-SHA256 签名，`HttpOnly` Cookie + Bearer Token |
| 删帖鉴权 | `id = ? OR ip = ?`，且裸信任 `X-Forwarded-For` | 仅校验已认证的 `author_id`（`WHERE no = ? AND id = ?`），并在事务中加锁同步更新 `replynum` |
| 随机池接口 | `fmt.Sprintf("... FROM %s", table)` 存在 SQL 注入与任意建表 | 固定单表 `random_pools(id, pool, url)` + 参数化 `WHERE pool = ?` + 零分配 ASCII 校验 |
| 中间件隔离 | 全局挂载开放 `ProxyMiddleware`（SSRF）与全反射 CORS | v3 路由独立分组，移除 `ProxyMiddleware`，采用显式 `SHIJIMA_CORS_ORIGINS` 白名单 |
| 资源路径 | 读写删全挤在 `/api/v2/` 根路径，用 `GET ?delete=` 删除 | 标准 REST 资源层级：`/boards/:bid/threads`、`/threads/:tid/replies`、`DELETE` 语义明确 |
| 查询性能与 CPU | `getBoard` / `getNewReactions` 存在 N+1、正则热点、重复序列化 | 单条窗口函数批量预取 + 预序列化 `MicroCache` + `sync.Pool` 零拷贝流式转发 + 零自旋队列 |
| 事务一致性 | 发帖/回帖与 `board.replynum` 更新无事务 | `createThread`、`createReply`、`softDeleteThread` 全量事务化 |
| Agent 与 AI 能力 | 仅零散 `@bot` 与裸反代，无结构化咨询与流控 | 新增无状态 Streamable HTTP MCP 魔法接口、JSON 咨询端点、以及带限流/排队/白名单绕过的 OAI 网关 |

## 2. 环境变量配置

v3 通过 `internal/service/moonchan/main.go` 自动挂载至 `/api/v3`，全部配置项如下：

| 环境变量 | 必填 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `SHIJIMA` | 是 | 空（不启动） | 服务监听地址（如 `127.25.5.18:8080`） |
| `MARIADB` | 是 | 空 | MariaDB DSN |
| `SALT` | 否 | 空 | HMAC-SHA256 会话签名密钥，允许为空（空时以空密钥签名，与 v2 空 SALT 行为一致） |
| `SHIJIMA_ADMIN_TOKEN` | 否 | 空 | 管理员接口密钥（`X-Admin-Token`），未配置时管理员接口返回 `503` |
| `SHIJIMA_CORS_ORIGINS` | 否 | 空（同源） | 逗号分隔的允许跨域源白名单，如 `https://moonchan.xyz` |
| `SHIJIMA_COOKIE_INSECURE` | 否 | `0` | 设为 `1` 时允许非 HTTPS 下发 Cookie（仅限本地开发） |
| `SHIJIMA_V3_LEGACY_COOKIE` | 否 | `1` | 默认兼容读取 v2 `auth` Cookie；设为 `0` 关闭旧 Cookie 兼容 |
| `SHIJIMA_V3_CACHE_TTL_MS` | 否 | `3000` | 热点只读接口预序列化微缓存 TTL（毫秒），设为 `-1` 关闭 |
| `SHIJIMA_OAI_DEFAULT_ENDPOINT` | 否 | 空 | OAI 网关默认上游 Base URL（如 `https://api.openai.com/v1`） |
| `SHIJIMA_OAI_DEFAULT_KEY` | 否 | 空 | 默认上游池使用的服务端 API Key |
| `SHIJIMA_OAI_DEFAULT_MODEL` | 否 | 空 | 咨询接口未传 `model` 时的默认模型名 |
| `SHIJIMA_OAI_WHITELIST_ENDPOINTS` | 否 | 空 | 逗号分隔的第三方 OAI 白名单 Base URL（配合用户自带 Token 可绕过限流与排队） |
| `SHIJIMA_OAI_MAX_CONCURRENT` | 否 | `4` | 共享池最大并发执行槽位 |
| `SHIJIMA_OAI_MAX_QUEUE` | 否 | `32` | 共享池最大排队长度（超出直接返回 `429 QUEUE_FULL`） |
| `SHIJIMA_OAI_QUEUE_TIMEOUT_SEC` | 否 | `30` | 排队最大等待秒数（超时返回 `504 QUEUE_TIMEOUT`） |
| `SHIJIMA_OAI_RPM` | 否 | `10` | 共享池单身份每分钟请求上限 |
| `SHIJIMA_OAI_DAILY_LIMIT` | 否 | `100` | 共享池单身份每日请求上限 |

## 3. 通用协议规范

### 3.1 统一响应封装

所有 REST 成功响应均返回 `data` 字段；分页列表额外附带 `meta` 字段：

```json
{
  "data": [],
  "meta": {
    "page": 1,
    "page_size": 15,
    "has_more": true
  }
}
```

所有错误响应均返回标准 HTTP 状态码与机器可读错误码，不暴露内部 SQL 错误细节：

```json
{
  "error": {
    "code": "NOT_FOUND",
    "message": "requested resource does not exist"
  }
}
```

### 3.2 认证方式

需要认证的接口按以下优先级解析身份：

1. 请求头 `X-Moonchan-Token: <id>.<hmac_sha256_hex>`（当 `Authorization` 需要携带第三方 OAI API Key 时优先使用）
2. 请求头 `Authorization: Bearer <id>.<hmac_sha256_hex>`
3. Cookie `mc_v3_auth=<id>.<hmac_sha256_hex>`（`HttpOnly`、`Path=/api/v3`）
4. 当 `SHIJIMA_V3_LEGACY_COOKIE != 0` 时，兜底校验旧版 `auth=<id>|<sha256(id+salt)>`

所有请求体默认限制为 **1 MiB**（`http.MaxBytesReader`）。

## 4. 核心论坛接口明细

### 4.1 健康检查与会话

| 方法与路径 | 认证 | 说明 |
| :--- | :--- | :--- |
| `GET /api/v3/health` | 无 | 执行 `db.PingContext`，正常返回 `200 {"data":{"status":"ok"}}`，异常返回 `503` |
| `POST /api/v3/sessions` | 无 | 服务端生成 8 位随机匿名 ID 并签发 HMAC Token，写入 `mc_v3_auth` Cookie，返回 `201` |
| `GET /api/v3/sessions/me` | 用户 | 返回当前已认证的匿名 ID：`{"data":{"id":"Ab12Cd34"}}` |

### 4.2 版块、串、反应与随机池

| 方法与路径 | 认证 | 参数 / 请求体 | 说明 |
| :--- | :--- | :--- | :--- |
| `GET /api/v3/boards/:bid/threads` | 无 | `page` (默认 1)、`page_size` (1-50)、`preview_replies` (0-10) | 批量预取回复预览；第 1 页命中 `MicroCache` 零序列化直出；敏感版块（`46`/`48`/`103`）对爬虫返回空列表 |
| `POST /api/v3/boards/:bid/threads` | 用户 | JSON: `title`, `name`, `image`, `content` | 事务创建新串并挂板，失效该版块缓存，异步安全触发 `@bot`，返回 `201` + `ThreadDTO` |
| `GET /api/v3/threads/:tid` | 无 | `page` (默认 1)、`page_size` (1-100) | 单串详情及分页回复，`reply_count` 与 `meta.total` 均为非负数 |
| `POST /api/v3/threads/:tid/replies` | 用户 | JSON: `title`, `name`, `image`, `content` | 事务校验父串为顶层串（`r = 0`），插回复并更新 `replynum` 与 `last`，返回 `201` |
| `DELETE /api/v3/threads/:tid` | 用户 | 无 | 事务加锁校验 `id == 当前用户`，软删除并同步重算父串 `replynum`，返回 `204` |
| `GET /api/v3/threads/:tid/reactions` | 无 | 无 | 返回有序数组 `[{"emoji":"👍","count":3}]` |
| `POST /api/v3/threads/:tid/reactions` | 用户 | JSON: `{"emoji": "👍"}` (1-64 字节) | 累加反应计数并刷新 LRU；`🎲` 自动发 `@rd 1d100` 回复 |
| `GET /api/v3/reactions/recent` | 无 | `limit` (1-50)、`preview_replies` (0-10) | 命中 `MicroCache`；批量查库并安全跳过已删帖 |
| `DELETE /api/v3/reactions/recent/:tid` | 管理员 | Header: `X-Admin-Token` | 从最近反应 LRU 移除指定 `tid`，返回 `204` |
| `GET /api/v3/covers/random` | 无 | `format=json`（可选） | 默认 `302` 重定向，或返回 JSON |
| `POST /api/v3/covers` | 用户 | JSON: `{"url":"https://..."}` | 校验 `http/https` URL 后写入 `cover` 表，返回 `201` |
| `GET /api/v3/pools/:pool/random` | 无 | `format=json`（可选） | `pool` 经零分配 ASCII 校验后从固定表 `random_pools` 参数化随机查询 |
| `POST /api/v3/pools/:pool` | 用户 | JSON: `{"url":"https://..."}` | 写入 `random_pools`（禁止 `pool=cover`），返回 `201` |
| `GET /api/v3/threads/:tid/bots/:bot` | 无 | `q` | `:bot` 可带或不带 `@`；`done` 返回 `200`，`pending` 返回 `202` |
| `POST /api/v3/threads/:tid/bots/:bot` | 用户 | `q` | 校验帖子存在后触发 `bot.Request`，返回 `202` |

## 5. Agent MCP 魔法接口与文字咨询

### 5.1 无状态 Streamable HTTP MCP：`POST /api/v3/mcp`

采用标准 MCP JSON-RPC 2.0（协议版本 `2025-03-26`），无长连接 SSE 保活开销，适合低配服务器长期运行。支持方法：`initialize`、`notifications/*`、`ping`、`tools/list`、`tools/call`。

内置 5 个 Agent 工具（均同时返回 `content[].text` 与 `structuredContent` 结构化 JSON）：

| 工具名 | 必填参数 | 说明 |
| :--- | :--- | :--- |
| `moonchan_consult` | `prompt` | 文字咨询魔法工具：可选传入 `tid` 自动注入该串上下文，默认开启 `json_mode=true` 要求模型返回 JSON 并自动解析到 `parsed_json`；支持传入白名单 `endpoint` + `token` 绕过限流排队 |
| `moonchan_list_board` | `bid` | 读取版块主题列表与回复预览 |
| `moonchan_get_thread` | `tid` | 读取单串及分页回复 |
| `moonchan_search_threads` | `query` | 按关键词检索未删除的串（可选 `bid`、`limit`） |
| `moonchan_get_reactions` | `tid` | 读取指定串的有序 Reaction 计数 |

MCP `tools/call` 调用示例：

```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "tools/call",
  "params": {
    "name": "moonchan_consult",
    "arguments": {
      "prompt": "总结这个串的核心观点并给出情感倾向",
      "tid": 145001,
      "json_mode": true
    }
  }
}
```

### 5.2 直连文字咨询接口：`POST /api/v3/agent/consult`

面向不需要 JSON-RPC 封装的轻量 Agent 或脚本，直接提交文字咨询并返回结构化 JSON：

```json
{
  "prompt": "把这段话提炼成 3 个标签",
  "system": "严格输出 JSON：{\"tags\":[]}",
  "tid": 145001,
  "json_mode": true,
  "endpoint": "https://api.deepseek.com/v1",
  "token": "sk-your-key"
}
```

响应示例：

```json
{
  "data": {
    "answer": "{\"tags\":[\"技术\",\"架构\",\"Go\"]}",
    "parsed_json": { "tags": ["技术", "架构", "Go"] },
    "model": "deepseek-chat",
    "usage": { "prompt_tokens": 42, "completion_tokens": 18, "total_tokens": 60 },
    "bypassed_queue": true
  }
}
```

## 6. OpenAI 兼容网关（流控、排队与白名单绕过）

### 6.1 端点列表

| 方法与路径 | 说明 |
| :--- | :--- |
| `POST /api/v3/oai/v1/chat/completions` | OpenAI Chat Completions 兼容接口，同时支持普通 JSON 与 `stream: true` SSE 流式透传 |
| `GET /api/v3/oai/v1/models` | 转发上游 `/models`（支持 `X-OAI-Endpoint` 与 `X-Upstream-Token`） |
| `GET /api/v3/oai/status` | 零锁原子快照，返回当前并发数、排队长度、累计绕过次数与限流配置 |

### 6.2 可选 Endpoint 与白名单 BYOK 绕过规则

调用方可通过请求头 `X-OAI-Endpoint`（或查询参数 `?endpoint=`）指定上游 Base URL，通过 `X-Upstream-Token`（或在指定 `X-OAI-Endpoint` 时的 `Authorization: Bearer <key>`）传入自己的第三方 API Key：

| 场景 | 行为 | 响应头 `X-OAI-Queue-Bypass` |
| :--- | :--- | :--- |
| 未传 `endpoint`（走默认共享池） | 校验 RPM + 每日配额 -> 进入零自旋并发队列 -> 使用服务端 `SHIJIMA_OAI_DEFAULT_KEY` 转发 | `false` |
| 传入白名单 `endpoint` + 自带 `token` | **直接绕过次数限制与并发排队**，使用用户 `token` 直连该白名单第三方服务 | `true` |
| 传入白名单 `endpoint` 但未传 `token` | 走服务端共享配额与并发队列（防止白嫖服务端 Key 绕过流控） | `false` |
| 传入非白名单 `endpoint` | 立即返回 `403 ENDPOINT_NOT_WHITELISTED`（杜绝 SSRF） | — |

共享池受限响应会附带 `X-RateLimit-Remaining-Minute`、`X-RateLimit-Remaining-Day` 与 `Retry-After` 请求头；队列满立即返回 `429 QUEUE_FULL`，排队超时返回 `504 QUEUE_TIMEOUT`，客户端中途断开连接会立即通过 `ctx.Done()` 释放排队名额。

## 7. 低 CPU 消耗架构设计

v3 针对低配 VPS / 单机部署做了全链路 CPU 瘦身：

1. **零拷贝缓冲池流式转发（`copyBufPool`）**：OAI 网关使用 `sync.Pool` 复用 32 KiB `[]byte` 配合 `io.CopyBuffer` 直接透传响应体，并在 `http.Transport` 上开启 `DisableCompression: true` 与 HTTP/2 连接池复用，避免无意义的 gzip 解压/重压缩与大对象 JSON 反射解析。
2. **预序列化微缓存（`MicroCache`）**：版块首页（`page=1`）和最近反应列表直接缓存序列化好的 JSON `[]byte`，命中时通过 `c.Data` 零分配直出（跳过 SQL 与 `encoding/json`）；写入/删帖时按前缀精准失效；采用惰性过期清理，**空闲时无后台 Ticker 协程空转**。
3. **零自旋并发排队与 O(1) 整数分桶限流**：OAI 并发槽位基于 Go 原生 buffered `chan struct{}` + `atomic.Int64`，排队协程完全挂起（0% CPU 占用）；限流器仅做 `unix / 60` 与 `unix / 86400` 整数比对，无后台扫描线程。
4. **消除热路径正则与冗余分配**：移除 `poolNameRegex` 和 `searchBotRegex`，改为零分配 ASCII 字节循环（`isValidPoolName`）与按需子串匹配（`containsSearchBot`）；批量预取回复由 N+1 降为单条窗口函数 SQL；`getThreadsByIDs` 移除 $O(N^2)$ 切片查找改为 $O(1)$ 字段判断；MCP `tools/list` Schema 在进程启动时静态常驻。

## 8. 附带修复的底层 Bug 与 v2 迁移对照

补丁同时修复了 `internal/service/moonchan/bot` 中三处高危 Bug：`bot/sql.go` 中 `InsertOrUpdate` 的无限递归栈溢出与空指针保护、`bot/bot.go` 校验失败漏写 `return`，以及 `randomResponse` 中 `d <= 0` 导致的 `Intn` panic。

| 业务动作 | v2 调用方式 | v3 调用方式 |
| :--- | :--- | :--- |
| 获取身份 | `GET /api/v2/cookie` | `POST /api/v3/sessions` |
| 版块列表 | `GET /api/v2/?bid=1&pn=0`（0-based） | `GET /api/v3/boards/1/threads?page=1`（1-based） |
| 串详情 | `GET /api/v2/?tid=100&pn=0`（`num` 为负数） | `GET /api/v3/threads/100?page=1`（`reply_count` 为非负数） |
| 发新串 / 回复 | `POST /api/v2/?bid=1` / `?tid=100` | `POST /api/v3/boards/1/threads` / `/threads/100/replies` |
| 删帖 | `DELETE /api/v2/?no=100` | `DELETE /api/v3/threads/100` |
| 添加反应 | `POST /api/v2/reaction/100`（`plain/text`） | `POST /api/v3/threads/100/reactions`（JSON） |
| 移出最近反应 | `GET /api/v2/new_reactions?delete=100` | `DELETE /api/v3/reactions/recent/100`（`X-Admin-Token`） |
| 随机池 | `GET/POST /api/v2/random?table=foo` | `GET /api/v3/pools/foo/random` / `POST /api/v3/pools/foo` |
| Agent 文字咨询 | 无 | `POST /api/v3/mcp`（`moonchan_consult`）或 `POST /api/v3/agent/consult` |
| OAI 兼容对话 | 无（仅裸反代） | `POST /api/v3/oai/v1/chat/completions`（带排队/限流/白名单 BYOK 绕过） |

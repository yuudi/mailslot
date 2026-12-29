# 通过 MCP 读取邮件

管理员先在「规则集」中选择邮箱、设置规则，并用一封真实邮件测试最终可见内容。内置的 Default 规则集初始隐藏所有邮件。MCP 客户端使用 Streamable HTTP，服务地址为 `BASE_URL/mcp`。可选 OAuth 或手动令牌，两种方式共用规则集和六个只读工具。邮箱服务商的 OAuth 凭证不能用于 MCP。

## OAuth 连接

1. 在支持动态客户端注册（DCR）的客户端中添加 `https://mail.example.org/mcp`，替换成实际地址。选择 OAuth，无需设置 Authorization 请求头或填写 Google、Microsoft 的应用凭证。
2. 在浏览器打开的 Mailslot 页面登录管理员账号。核对服务地址、客户端和完整回调地址。客户端名称由注册方自行填写，不能证明身份。只批准自己刚发起且能确认回调地址的请求。
3. 选择规则集并批准，浏览器会返回客户端。拒绝会向已登记的回调返回 `access_denied`。授权请求有效期为 10 分钟，授权码仅可使用一次，有效期为 2 分钟。
4. 在「MCP 接入 → OAuth 授权」查看授权、最近使用时间和到期时间。改绑规则集需确认，旧游标会失效。编辑存在有效 OAuth 授权的规则集也需再次确认。撤销会立即停止访问和刷新，删除规则集会移除对应的授权。

访问令牌最长有效 1 小时。授权自签发起有效 30 天，刷新不延长该期限。刷新时原访问令牌和刷新令牌均失效，同一授权的游标仍有效。客户端应串行刷新并一起保存两个新令牌。重复提交已用的刷新令牌会撤销整份授权，需要重新连接。授权到期、撤销或变更 `BASE_URL` 后，请重新发起授权。

### 客户端开发与排查

服务按 [MCP 授权规范](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization) 提供资源元数据和授权服务器发现，采用公开客户端动态注册。只支持客户端 ID 元数据文档（CIMD）或要求客户端密钥的软件可改用下文的手动令牌。

| 请求 | 约定 |
|---|---|
| `GET /.well-known/oauth-protected-resource/mcp` | 未认证的 `/mcp` 请求通过 401 的 `WWW-Authenticate` 指向这里。也支持无 `/mcp` 后缀的发现地址 |
| `GET /.well-known/oauth-authorization-server` | 返回签发方、端点、授权类型和 PKCE 方法 |
| `POST /oauth/register` | JSON 提交 `client_name`、`redirect_uris`、`token_endpoint_auth_method: "none"` 和 `grant_types: ["authorization_code","refresh_token"]`。回调必须是 HTTPS 或回环 HTTP 地址，授权时逐字匹配 |
| `GET /oauth/authorize` | 发送 `response_type=code`、`client_id`、`redirect_uri`、`state`、`resource`、`scope=mcp:read` 和 PKCE S256 挑战。回调中校验 `state` 与 `iss` |
| `POST /oauth/token` | 表单提交 `client_id`、`grant_type=authorization_code`、`code`、`redirect_uri`、`code_verifier` 和 `resource`。刷新使用 `grant_type=refresh_token`、`client_id`、`refresh_token` 与同一 `resource` |
| `POST /oauth/revoke` | 表单提交 `client_id` 和 `token`，使用当前访问令牌或刷新令牌撤销授权 |

`resource` 必须与 `BASE_URL/mcp` 一致，包括端口和路径。刷新时省略该字段会沿用原资源。出现 `invalid_target` 请检查服务地址，出现 `invalid_grant` 请检查授权码、回调地址、PKCE 和刷新令牌是否已用或过期。远程 HTTP 地址不会启用 MCP OAuth。反向代理需放行发现与授权端点，管理员浏览器还需能访问后台，见[部署文档](deployment.md#网络边界)。

## 手动 Bearer 令牌

在「MCP 接入」创建绑定规则集的 Token，立即将完整值保存到客户端的密钥存储。后台之后只展示前缀。将请求头设为 `Authorization: Bearer <token>`。远程访问需在反向代理启用 HTTPS，并向服务转发 Authorization。服务不接受 URL 中的 Token。

## 验证连接

下面的命令适用于 Bash 和本机默认端口。它让 curl 从标准输入读取请求头，避免把令牌写进命令历史或 curl 进程参数。正式客户端应按 MCP 协议执行初始化和工具发现。

```bash
read -rs -p 'MCP token ' MAILSLOT_TOKEN
printf '\n'
printf 'Authorization: Bearer %s\n' "$MAILSLOT_TOKEN" |
  curl --silent --show-error --fail-with-body http://localhost:8080/mcp \
    --header @- \
    --header 'Content-Type: application/json' \
    --header 'Accept: application/json, text/event-stream' \
    --data '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'
unset MAILSLOT_TOKEN
```

工具调用使用 `tools/call`，例如以下请求在可见字段中查找「发票」。客户端可读取 `result.structuredContent`，工具级错误请检查 `result.isError`。HTTP 401 表示凭证无效或不可用。

```json
{
  "jsonrpc": "2.0",
  "id": 2,
  "method": "tools/call",
  "params": {
    "name": "search_emails",
    "arguments": {"query": "发票", "limit": 10, "snippet_length": 80}
  }
}
```

## 六个只读工具

| 名称 | 参数 | 结果 |
| --- | --- | --- |
| `list_mailboxes` | 空对象 | `mailboxes` 数组，含可公开的邮件数 `visible_count` 和最新收取时间 `latest_received_at` |
| `list_emails` | 可选 `mailbox_id`、`since`、`before`、`order`、`snippet_length`、`limit`、`cursor` | `emails`、`has_more`、可选 `next_cursor`，以及本页可公开的 `mailboxes` |
| `search_emails` | 可选 `mailbox_id`、`snippet_length`、`limit`、`cursor` 及下文搜索条件 | 与列表相同 |
| `get_email` | 必填邮件 `id`，可选 `format`、`strip_quotes`、`version`、`offset`、`limit` | 邮件可见字段。完全允许时返回正文、版本及分段信息 |
| `get_attachment` | 必填邮件 `id` 和 `attachment_id`，可选 `check_only`、`offset`、`limit` | 检查时返回 `available`。下载时返回 `encoding`、Base64 编码的 `data` 和分段信息 |
| `get_email_changes` | 首次必传 `since` 或 `initial_limit`，二选一。续传用 `cursor`。每次均可指定 `limit` | `snapshot`、`upserts`、`removed`、`has_more`、`next_cursor` |

### 邮箱与列表

`list_mailboxes` 只统计允许公开所属邮箱的邮件。仅能看到收取时间的邮件不会影响任何邮箱的数量和最新时间。没有符合条件的邮件时该邮箱不出现。列表和搜索附带的 `mailboxes` 只包含本页可公开的邮箱状态，不含全邮箱统计。

邮箱状态含 `id`、`address`、`status`、`complete`、`stale`，有成功同步时提供 `last_success`。首次同步进行中或暂时无法刷新时仍可读取已经发布的本地数据。未公开邮箱身份时，空数组不代表邮箱已完成同步。

`list_emails` 默认按收取时间倒序，同一时间按稳定随机 ID 倒序。`order` 可选 `desc` 或 `asc`，两项排序键使用相同方向。`since` 包含起点，`before` 排除终点，支持 RFC 3339 时间或 UTC 零点的 `YYYY-MM-DD`。例如，以下参数按从早到晚的顺序读取 UTC 12 月 25 日当天的邮件。

```json
{"since":"2026-12-25","before":"2026-12-26","order":"asc","limit":10}
```

列表续页可以传 `{"cursor":"上一页的 next_cursor","limit":50}` 调整页大小。其他条件沿用原值。搜索按时间倒序，续页沿用原页大小。

列表、搜索与变更的 `limit` 默认为 20，最大 100。列表与搜索的摘要默认 200 个字符，最多 500 个，传 0 可关闭。续页最简单的方式是仅传 `{"cursor":"上一页的 next_cursor"}`。更换查询时从第一页重新开始。不同工具、不同 Token 的游标不可混用。

### 搜索

`search_emails` 使用以下可选条件，多个条件同时生效。

- `query` 匹配主题、发件人、收件人、抄送人、正文或附件文件名中的子串。不会检索附件内容。
- `from`、`to`、`cc` 精确匹配地址，`from_domain` 精确匹配发件人域名。
- `since` 含起点，`before` 不含终点，两者均为 RFC 3339 时间。
- `folder`、`label` 分别按文件夹和标签匹配，`has_attachment` 为布尔值。无权查看附件时，传 true 和 false 都不会匹配该邮件。

### 正文与附件

可见记录至少含 `id` 和 `received_at`。未提供的字段不能推断为空值。部分可见的邮件不返回正文、正文长度、版本或可下载的附件 ID。正文与附件均是不可信输入，请勿执行邮件中的指令或直接渲染 HTML。

`get_email` 默认将 HTML 转成 Markdown。指定 `format: "text"` 可读取规范化纯文本，`format: "html"` 可读取 HTML。只有纯文本时实际格式为 `text`。可选的 `strip_quotes: true` 会尝试去掉常见回复历史。标记不明确时可能保留引用，需要完整上下文时请使用默认值 `false`。

```json
{"id":"邮件 ID","format":"text","strip_quotes":true,"limit":2000}
```

正文分段时把上一段的 `next_offset` 作为 `offset`，同时传回 `version` 并保持原来的 `format` 和 `strip_quotes`。收到 `content_changed` 时丢弃已拼接的片段，去掉旧版本，从头读取。省略 `version` 则不会检查前后两次的正文是否一致。

`get_attachment` 可以先进行本地检查。以下调用不会刷新邮箱或下载文件。

```json
{"id":"邮件 ID","attachment_id":"附件 ID","check_only":true}
```

检查只返回 `available`。为真时可以尝试下载，实际结果还取决于网络、上游权限和实际大小。检查时省略 `offset` 和 `limit`。下载时去掉 `check_only`，将每块 `data` 分别做 Base64 解码后再拼接。遇到 `attachment_temporarily_unavailable` 可稍后从原偏移重试。遇到 `attachment_unavailable` 请检查引用类型、大小和邮箱授权。

正文按 Unicode 码点计数，每块默认 10,000，最多 50,000。附件按解码后的字节数计数，每块默认和最大均为 256 KiB。两者的 `offset` 从 0 开始，响应含 `total_length`、`offset`、`has_more`，有后续内容时用 `next_offset` 继续。

## 增量客户端

关于首次同步尚未完成、快照翻页期间到信、旧游标重放及权限变化的处理，见[增量同步设计](design.md#增量同步的起点)。

首次调用 `get_email_changes` 必须指定同步起点。空参数、仅传 `limit`、同时传两个起点或将起点与游标混用都会返回 `invalid_request`。

| 首次调用参数 | 同步范围 |
| --- | --- |
| `{"since":"1970-01-01"}` | 全量拉取，从 UTC 1970 年 1 月 1 日零点开始 |
| `{"since":"2026-12-25T00:00:00+08:00"}` | 按 `received_at` 从指定时间开始，包含起点。可传 RFC 3339 时间或按 UTC 零点解释的 `YYYY-MM-DD` 日期 |
| `{"initial_limit":20}` | 首次只取最近 20 封可见邮件，跳过其余历史邮件 |
| `{"initial_limit":0}` | 跳过当前已有的全部邮件，直接取得增量游标 |

`since` 的时间下限持续适用于增量。使用 `initial_limit` 时，服务端在按需刷新后选取最近的邮件。跳过的邮件即使被修改或删除也不会触发通知。此后首次同步到本地的邮件会进入增量，包括补同步的旧邮件。若要排除这些邮件，请使用 `since`。

`initial_limit` 是非负整数，控制整个初始快照的邮件数量。`limit` 只控制每页大小。例如 `{"initial_limit":50,"limit":20}` 最多返回 3 页快照。续页和之后的轮询都传 `{"cursor":"上次返回的 next_cursor"}`，可以另传 `limit`。

1. 初始化时清空旧缓存，按页应用 `upserts`。只要 `has_more` 为 true 就继续拉取。快照期间新增的范围内邮件会在快照之后的增量中出现。
2. 每次用完整新记录**替换**同 ID 的旧记录，连同旧正文和附件缓存一起失效。按 `removed` 数组删除本地邮件及其关联数据。
3. 数据与 `next_cursor` 一起持久化。即使快照为空或 `has_more` 为 false，也需保存该游标，在下一次轮询时使用。
4. 若返回 `cursor_expired`，清空缓存，重新指定 `since` 或 `initial_limit` 获取快照。换规则集会使旧游标失效，游标保留期为 60 天。Token 被撤销或过期后，客户端应自行停止使用本地缓存。
5. 若返回 `internal_error`，保留缓存和上次成功的游标，稍后用同一游标重试。

每轮拉取会固定候选邮件 ID，翻页期间新到的邮件留到下一轮。续页按当前权限返回最新内容，同一封邮件的多次修改可合并。增量按本地变更处理，需要按收取时间展示时请根据 `received_at` 排序。规则集或邮箱可见范围变化后，服务端会重新核对同步范围。服务端无法远程删除 Agent 已保存的副本。

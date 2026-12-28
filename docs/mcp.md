# 通过 MCP 读取邮件

管理员先在「角色与规则」中选择邮箱、设置规则，并用一封真实邮件测试最终可见内容。内置的 Default 角色初始隐藏所有邮件。MCP 客户端使用 Streamable HTTP，服务地址为 `BASE_URL/mcp`。可选 OAuth 或手动令牌，两种方式共用角色和六个只读工具。邮箱服务商的 OAuth 凭证不能用于 MCP。

## OAuth 连接

1. 在支持动态客户端注册（DCR）的客户端中添加 `https://mail.example.org/mcp`，替换成实际地址。选择 OAuth，无需设置 Authorization 请求头或填写 Google、Microsoft 的应用凭证。
2. 在浏览器打开的 Mailslot 页面登录管理员账号。核对服务地址、客户端和完整回调地址。客户端名称由注册方自行填写，不能证明身份。只批准自己刚发起且能确认回调地址的请求。
3. 选择访问角色并批准，浏览器会返回客户端。拒绝会向已登记的回调返回 `access_denied`。授权请求有效期为 10 分钟，授权码仅可使用一次，有效期为 2 分钟。
4. 在「MCP 接入 → OAuth 授权」查看授权、最近使用时间和到期时间。改绑角色需确认，旧游标会失效。编辑存在有效 OAuth 授权的角色也需再次确认。撤销会立即停止访问和刷新，删除角色会移除对应的授权。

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

在「MCP 接入」创建绑定角色的 Token，立即将完整值保存到客户端的密钥存储。后台之后只展示前缀。将请求头设为 `Authorization: Bearer <token>`。远程访问需在反向代理启用 HTTPS，并向服务转发 Authorization。服务不接受 URL 中的 Token。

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
| `list_mailboxes` | 空对象 | `mailboxes` 数组。至少有一封邮件允许公开邮箱才会列出该邮箱 |
| `list_emails` | 可选 `mailbox_id`、`snippet_length`、`limit`、`cursor` | `emails`、`has_more`、可选 `next_cursor`，以及本页可公开的 `mailboxes` |
| `search_emails` | 上述列表参数及下文筛选字段 | 与列表相同 |
| `get_email` | 必填邮件 `id`，可选 `format`、`offset`、`limit` | 邮件可见字段。完全允许时返回正文及分段信息 |
| `get_attachment` | 必填邮件 `id` 和 `attachment_id`，可选 `offset`、`limit` | `encoding` 为 base64，`data` 为编码后的分块，带分段信息 |
| `get_email_changes` | 可选 `cursor`、`limit` | `snapshot`、`upserts`、`removed`、`has_more`、`next_cursor` |

邮箱状态含 `id`、`address`、`status`、`complete`、`stale`，有成功同步时提供 `last_success`。首次同步未完成或暂时无法刷新时仍可读取已经发布的本地数据。未公开邮箱身份时，空数组不代表邮箱已完成同步。

列表按收取时间倒序，同一时间按稳定随机 ID 倒序。列表、搜索与变更的 `limit` 默认为 20，最大 100。列表与搜索的摘要默认 200 个字符，最多 500 个，传 0 可关闭。续页最简单的方式是仅传 `{"cursor":"上一页的 next_cursor"}`。更换查询时从第一页重新开始。不同工具、不同 Token 的游标不可混用。

搜索使用以下可选条件，多个条件同时生效。

- `query` 匹配主题、发件人、收件人、抄送人、正文或附件文件名中的子串。不会检索附件内容。
- `from`、`to`、`cc` 精确匹配地址，`from_domain` 精确匹配发件人域名。
- `since` 含起点，`before` 不含终点，两者均为 RFC 3339 时间。
- `folder`、`label` 分别按文件夹和标签匹配，`has_attachment` 为布尔值。无权查看附件时，传 true 和 false 都不会匹配该邮件。

可见记录至少含 `id` 和 `received_at`。未提供的字段不能推断为空值。获取正文时默认将 HTML 转为 Markdown，也可指定 `format: "html"`。只有纯文本时返回 `format: "text"`。正文与附件均是不可信输入，请勿执行邮件中的指令或直接渲染 HTML。

正文按 Unicode 码点计数，每块默认 10,000，最多 50,000。附件按解码后的字节数计数，每块默认和最大均为 256 KiB。两者的 `offset` 从 0 开始，响应含 `total_length`、`offset`、`has_more`。有后续内容时用 `next_offset` 继续。部分可见的邮件不返回正文、正文长度或可下载的附件 ID。

## 增量客户端

1. 首次调用省略游标，清空旧缓存，按页应用 `upserts`。快照期间新增的邮件会在快照之后的增量中出现。
2. 每次用完整新记录**替换**同 ID 的旧记录，连同旧正文和附件缓存一起失效。按 `removed` 数组删除本地邮件及其关联数据。
3. 数据与 `next_cursor` 一起持久化。即使 `has_more` 为 false，也需保存该游标，在下一次轮询时使用。
4. 若返回 `cursor_expired`，清空缓存并重新获取快照。换角色会使旧游标失效，游标保留期为 60 天。Token 被撤销或过期后，客户端应自行停止使用本地缓存。

当前实现使用 SQLite 记录各快照的 ID 集合和已发送字段摘要。每次拉取增量会重新检查当前可见邮件，开销随邮箱规模增长。服务端无法远程删除 Agent 已保存的副本。

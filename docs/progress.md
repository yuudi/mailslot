# 首版实施与验收进度

按 [设计文档的验收边界](design.md#九验收边界) 核对。六阶段均已有实现。13/13 项已有离线验收覆盖。真实服务商账号尚未验证，Microsoft 公共应用注册尚未完成。后端在 `server/` 下通过了 `go vet ./...` 和 `go test -race -count=1 ./...`。调度与分页修改已回归。新增授权与增量测试见 [acceptance_test.go](../server/internal/access/acceptance_test.go)。

## 后续阶段 · MCP OAuth

已实现[基于规则集的 MCP OAuth 接入](mcp.md#oauth-连接)，保留手动 Bearer Token。支持公开客户端动态注册、发现、授权码与 PKCE S256、访问令牌和刷新令牌轮换、改绑及撤销。管理员在独立授权页核对回调地址并选择规则集，修改已有授权的规则集时需要再次确认。

- [HTTP 与 Go MCP SDK 测试](../server/mcp_oauth_test.go)已通过。覆盖发现、动态注册、登录与 CSRF、拒绝授权、回调及资源绑定、并发兑换、过期和服务重启、刷新重放撤权、字段隔离、游标续用与失效、手动令牌管理接口隔离、删除规则集级联撤权。SDK 在进程内完成发现、换取令牌与自动刷新。
- [浏览器测试](../web/test/ui.mjs)使用本地单文件和隔离数据库，已通过 Chrome 登录、拒绝、批准、返回模拟客户端、兑换、改绑及撤销后的 401 验证。Svelte 检查与构建、Go 静态检查、全量常规测试和竞态测试均通过。
- 尚未在公网反向代理和第三方客户端实机环境联调。当前只支持动态注册的公开客户端，未实现 CIMD 或客户端密钥认证。

## 规则集与管理后台

- TestIncompatibleDatabaseSchema 验证不兼容的数据库会被拒绝，TestSearchIndexReopen 验证数据库重开后 Unicode 全文索引仍可查询和更新。
- TestDraftMessageSummary 和 TestPreviewUnsavedRuleSet 覆盖本地邮件分页、搜索及未保存的规则集预览。TestPreviewMailboxVisibility 检查邮箱状态和同步范围对列表、可见总数及预览的影响。[浏览器测试](../web/test/ui.mjs)使用隔离数据库，验证全局继承、独立设置、取消与确认清除、草稿自动重测、归档邮件预览及宽窄屏布局。
- 浏览器测试还覆盖首次语言选择与持久化、SVG 图标、附件上限的 MB 与字节换算、邮箱本地邮件总数、邮件页码按钮与手动跳转。

## 六阶段进度

| 阶段 | 已完成的工作 | 待核对 |
|---|---|---|
| 服务基础 | 配置、主密钥、SQLite、会话、CSRF、路由与日志已有实现。配置校验、错误密钥拒绝、登录及退出已通过测试 | — |
| 接入与同步 | 四种接入路径、同步调度、范围与生命周期管理、附件缓存已实现。模拟 IMAP、Gmail History、Graph Delta、OAuth 回调与设备码测试通过 | 真实账号并存、异常恢复和长时间运行 |
| 授权与检索 | 规则集、Token、规则、可见性索引、FTS5 与增量记录已实现。授权隔离及检索测试通过 | — |
| MCP | 六个只读工具已有 HTTP 端到端测试，覆盖权限、游标、增量和分段读取 | — |
| 管理后台 | Svelte 双语页面、内嵌构建与浏览器测试脚本见 `web/` 和 `web/test/ui.mjs` | 真实邮件预览与授权流程 |
| 发布 | 双架构镜像已通过保存与加载。已有 Makefile、Dockerfile、Compose、环境变量示例、发布工作流和[部署文档](deployment.md) | — |

## 验收表

“已验证”限于表列离线测试及代码核对。模拟服务不代表真实账号已验证。

| 场景 | 状态 | 已通过的测试及其范围 | 验收缺口 |
|---|---|---|---|
| 接入与只读 | 已验证 | TestIMAPReadOnly、TestOAuthAndHistory、TestDeviceCodeFlow、TestGraphDelta、TestMCP 覆盖模拟接入及六工具发现。[TestProviderCoexistenceAndSharedOAuthApplication](../server/internal/mail/provider_coexistence_test.go) 验证五个邮箱四种配置并存、同一 Google OAuth 应用授权两个邮箱及各自独立刷新令牌 | 并存用例以模拟 HTTP 响应测试 Gmail API 和 Outlook Graph，Gmail IMAP 与自定义 IMAP 两个会话均使用 fake。真实账号检查见下文 |
| 首次同步 | 已验证 | TestResume 覆盖中断续传，TestAdministration 检查起始日零点保留。TestIMAPMirrorScopeAndRestore 验证两类范围、从新到旧、仅取附件元数据。浏览器验证预填与清空，60 天取值由 Mailboxes.svelte 中的 localDate(60) 确认 | — |
| 修改开始日期 | 已验证 | TestAdministration 覆盖预计数量、未确认不清理、确认后索引清理与旧任务写入拒绝。TestScopeRestoredFromBackup 验证重开数据库后保留 UTC+14 日期边界。浏览器验证跨时区重开、调晚取消后日期与邮件不变。TestIMAPMirrorScopeAndRestore 验证调早及清空日期后补齐历史 | — |
| 同步调度 | 已验证 | TestSyncLifecycle 覆盖任务复用、冷却、超时后继续、暂停及手动同步。TestMailboxChangesCarrySyncProgress 验证间隔、冷却和暂停恢复保留进度，范围变化与归档恢复使旧进度失效。TestRefreshSharesWaitBudget 验证两邮箱并行、共用 5 秒预算且超时后继续。TestDefaultPeriodicMirrorWithoutRequests 通过设置上次成功时间验证无请求时默认一小时到期调度，未到期不触发 | — |
| 镜像与去重 | 已验证 | TestPublish、TestSyncLifecycle 覆盖跨邮箱独立存储、失败保留与成功清理。TestIMAPReadOnly 验证模拟 Gmail 标签变化与 UIDVALIDITY 更新。TestGmailLabelReconciliationAndHistory 覆盖 Gmail API 标签改名、删除、中断重试和多类 History 事件跨页去重。TestIMAPMirrorScopeAndRestore 验证缩小后扩大范围和稳定 ID | — |
| 邮箱生命周期 | 已验证 | TestAdministration、TestOAuthAndHistory、TestChanges 覆盖归档清凭证、身份不匹配、移除通知和永久删除确认。TestRestoringMailboxDoesNotExposePersistedMessages 验证恢复期间禁止读取与刷新。浏览器验证归档详情与同地址独立添加。TestIMAPMirrorScopeAndRestore 验证恢复后清理云端已移除的邮件 | — |
| 附件 | 已验证 | TestCache、TestMCP 覆盖大小限制、缓存复用、LRU、归档下载限制、归档缓存不占活动配额及分段读取。TestOpenAttachmentSurvivesEviction 验证 Linux 上淘汰后已有读取继续、新请求可重新下载。TestAdminAttachmentStreamsFromCache 覆盖管理端流式响应，TestGmailAttachmentLimitStopsReadingResponse 验证超限停止读取上游 | — |
| 规则集隔离 | 已验证 | TestTokenIsolation、TestCursorExpiryAndPausedAccess 覆盖复制不带 Token、删除后失效、无效及过期认证。TestRuleSetCopyIsolatesConcurrentReaders 验证同一封邮件在两套规则集下的并行对照及复制后独立编辑 | — |
| 规则边界 | 已验证 | TestOrderAddressAndQuotes、TestUncertainty、TestResetOverrides、TestInFlightRevocation 覆盖顺序、引用、正则、不确定解析、恢复继承与在途撤权。TestRuleTruthTableAndIndependentMailboxRules 验证多条件 AND、OR 真值组合与独立规则完整替代 | — |
| 字段隔离 | 已验证 | TestMCP、TestChanges 覆盖仅时间可见、隐藏字段搜索与筛选、详情、附件及增量。TestHiddenFieldsLeaveCountsSnippetsAndPageBoundariesUnchanged 验证隐藏字段变化前后对照统计、摘要及分页边界 | — |
| 正文与游标 | 已验证 | TestMCP、TestCursorExpiryAndPausedAccess、TestTokenIsolation 覆盖中英文检索、Markdown、HTML、纯文本回退、Unicode 分段、附件偏移、跨 Token 和换规则集失效。TestCursorReadErrorPreservesClientState 验证数据库读取恢复后列表、搜索和增量可用原游标重试 | — |
| 增量权限 | 已验证 | [变更日志测试](../server/internal/access/change_log_test.go)覆盖变更合并、固定分页范围、权限复核、日志清理和续页重放。[初始化测试](../server/internal/access/changes_test.go)覆盖起点互斥、时区、空快照、数量限制、旧邮件跳过及分支恢复。TestChanges、TestHistoryBranches、TestCursorExpiryAndPausedAccess 覆盖快照期间新增、字段减少、隐藏变更静默、移除、分支游标及过期。TestChangesRetentionAndClientRemovalSets 验证 60 天滚动清理后仍有效的游标与不同客户端移除集合 | — |
| 部署与运维 | 已验证 | TestConfig、TestOpenDB、TestAdministration 覆盖缺失密码、错误主密钥、重启后旧会话失效及 CSRF。TestDotEnvPrecedence 验证环境变量优先级。单文件和容器实测见下文。TestJSONStdoutOmitsMCPSecrets 检查 JSON 标准输出、请求成功与失败记录及敏感测试值脱敏 | — |

最新追加的模拟用例覆盖 Gmail IMAP 多标签与移出收件箱、UIDVALIDITY 变化后重抓同一 UID、恢复身份不匹配时保留数据并阻止同步、网络中断保留已缓存附件。上述用例已在最终一轮静态检查与竞态测试中通过。

## 发布实测与剩余风险

- Linux AMD64、ARM64 静态 ELF 均已编译并核对校验和。AMD64 单文件通过 Chromium 内嵌后台测试，验证浏览器语言匹配、手动选择后刷新保持、清空日期、调晚预计清理一封后取消、归档邮件详情、恢复选项和同地址独立添加。
- AMD64 Docker 使用预编译程序构建。Compose 启动、重启、健康检查、内嵌页面、UID 65532、命名卷目录 0700 和 SQLite 文件 0600 检查均通过。ARM64 预编译镜像构建成功，ARM64 单文件在 QEMU 用户态下通过密钥生成、健康检查和后台页面检查。
- AMD64 与 ARM64 的预编译镜像均通过 `docker save`、`docker load` 和 SHA256 校验。AMD64 原生容器与 ARM64 仿真容器均通过 `/healthz`、内嵌 HTML 和非 root 数据权限检查。ARM64 测试仅在运行时注入 QEMU，交付镜像未修改。从源码构建 Docker 镜像时磁盘不足，未完成验证。未在原生 ARM64 主机上运行。这两项属于验证环境限制，未计作验收表中的额外条件。
- 发布前需用真实测试账号验证 Gmail 两种接入、Outlook、自定义 IMAP，核对同一 OAuth 应用授权多个邮箱、云端已读状态、标签变化和恢复后的镜像一致性。自定义 IMAP 仅按 TLS 端点和用户名核验身份，无法识别服务商重新分配同名账号的情况。

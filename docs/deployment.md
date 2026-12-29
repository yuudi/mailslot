# 部署 Mailslot 开发预览版

建议从独立的测试邮箱开始。服务只读访问上游，但本地数据库和缓存可包含完整邮件。请使用单实例和本机磁盘，不要在多个容器中共享同一个 SQLite 数据目录。

## 使用发行版可执行文件

下载对应 Linux 架构的压缩包和同一版本的 `SHA256SUMS`，放在同一个目录。以下以 AMD64 为例。ARM64 用户将命令中的 `amd64` 换成 `arm64`。[GitHub Releases](https://github.com/yuudi/mailslot/releases)

```sh
awk '$2 == "mailslot-linux-amd64.tar.gz"' SHA256SUMS | sha256sum --check &&
  tar -xzf mailslot-linux-amd64.tar.gz &&
  cd mailslot-linux-amd64
```

以专用非特权用户进入解压目录，准备配置文件。已有数据库时沿用原来的 `MASTER_KEY`，跳过密钥生成。

```sh
umask 077
test -e .env || cp .env.example .env
./mailslot generate-key
```

在当前目录的 `.env` 中设置下列变量。不要把配置文件、生成的密钥或数据目录提交到 Git。系统环境变量优先，即使值为空也会覆盖文件配置。

| 变量 | 配置方式 |
|---|---|
| ADMIN_PASSWORD | 必填。为固定用户名 admin 设置独立随机密码，重启后旧会话失效 |
| MASTER_KEY | 必填。粘贴上一步的标准 Base64 输出，对应 32 字节随机密钥 |
| LISTEN_ADDR | 直连本机建议 127.0.0.1:8080，默认 :8080 |
| BASE_URL | 默认 http://localhost:8080。远程使用带 https 的外部源地址，不含子路径 |
| DATA_DIR | 默认当前目录下的 data，现有数据目录及其 tmp、attachments 子目录需设为 0700 |
| LOG_LEVEL | debug、info、warn、error，默认 info |

执行 `./mailslot`，打开 <http://localhost:8080>，使用 `admin` 登录。可访问 `/healthz` 检查服务状态。首次打开时按浏览器语言偏好选择简体中文或英语。手动切换后，浏览器会记住选择。服务启动前会检查密钥，已有数据库与密钥不匹配时会退出。正式托管时设置固定工作目录，保留系统 CA 证书，交给服务管理器收集 stdout 的 JSON 日志并轮转。

## Docker Compose

在仓库根目录执行以下命令，拉取预构建镜像 `ghcr.io/yuudi/mailslot:latest`。已有数据库时沿用原来的 `MASTER_KEY`，跳过密钥生成。镜像内使用 UID 65532 和命名卷，Compose 将 8080 端口绑定到宿主机回环地址。

```sh
umask 077
test -e .env || cp .env.example .env
docker compose pull
docker compose run --rm --no-deps mailslot generate-key
```

填写主密钥、管理员密码和外部地址后执行 `docker compose up -d`。Compose 覆盖容器内的 DATA_DIR 和 LISTEN_ADDR。若改为绑定挂载，确保容器用户可读写目录且权限为 0700。不要执行会连同数据卷一起删除的 `down -v`。在支持 Buildx 的机器可用下列命令导出多架构 OCI 归档。

```sh
docker buildx build --platform linux/amd64,linux/arm64 --output type=oci,dest=mailslot.oci .
```

若使用预制镜像归档，选择与宿主机匹配的架构，先核对 SHA256，再导入镜像。以下以 AMD64 为例。通过 `MAILSLOT_IMAGE` 指定导入的镜像。

```sh
docker load -i mailslot-image-linux-amd64.tar.gz
export MAILSLOT_IMAGE=mailslot:linux-amd64
```

按上文准备 `.env`，跳过 `docker compose pull`。使用导入的镜像生成首次安装所需的密钥，填好 `MASTER_KEY` 和 `ADMIN_PASSWORD` 后，执行 `docker compose up -d --pull never`。

## 网络边界

应用只提供 HTTP。远程使用时由反向代理终止 HTTPS，保留原 Host、Authorization、Origin 请求头，禁用 MCP 响应缓冲。HTTPS 的 BASE_URL 会启用 Secure 会话 Cookie。后台和 API 建议仅允许管理网段。以下为 Nginx 已配置 TLS 的 server 块内示例，按实际网段调整。OAuth 回调含临时授权码，请避免记录原始 URL 和请求头。

```nginx
access_log off;
proxy_set_header Host $http_host;
proxy_http_version 1.1;
location = /mcp {
    proxy_buffering off;
    proxy_read_timeout 300s;
    proxy_pass http://127.0.0.1:8080;
}
# 使用 MCP OAuth 时放行发现、注册、授权和令牌端点
location ~ ^/\.well-known/(oauth-protected-resource(/mcp)?|oauth-authorization-server)$ {
    proxy_pass http://127.0.0.1:8080;
}
location ~ ^/oauth/(register|authorize|token|revoke)$ {
    proxy_pass http://127.0.0.1:8080;
}
location ~ ^/oauth/(google|microsoft)$ {
    proxy_pass http://127.0.0.1:8080;
}
location / {
    allow 127.0.0.1;
    allow 10.0.0.0/8;
    deny all;
    proxy_pass http://127.0.0.1:8080;
}
```

启用 MCP OAuth 时，`BASE_URL` 必须是客户端实际使用的 HTTPS 源地址。本地开发也可使用 `http://localhost:8080` 或回环 IP。元数据与令牌的资源绑定都以此为准。管理员批准请求时，浏览器还需能在该地址访问根页面、静态资源和 `/api/`，可从管理网段或 VPN 完成，无需向公网开放整个后台。只用手动令牌时，可在代理中省略上面两段 MCP OAuth 规则。

## 邮箱授权

在 Settings 中查看或配置同一个服务商共用的应用，再到 Mailboxes 逐个添加邮箱并独立授权。使用服务商返回的主邮箱地址。回调必须和后台显示的地址完全一致。更改应用配置后重新授权受影响的邮箱。若要彻底撤销第三方授权，还应在对应服务商的安全设置中撤销授权。

- **Gmail 应用专用密码**。开启两步验证并[创建应用专用密码](https://support.google.com/accounts/answer/185833?hl=zh-Hans)。若组织禁用此功能，请选 OAuth。不要输入 Google 主密码。
- **Google OAuth**。在 Google Cloud 项目启用 Gmail API，配置同意屏幕和测试用户，创建 Web 应用 OAuth 客户端。登记 `BASE_URL/oauth/google`，在后台填写 Client ID 和 Client Secret。授权范围包含 gmail.readonly 和用于核验身份的 openid。外部应用处于测试状态时刷新令牌可能很快过期。
- **Microsoft 设备码**。发行包有内置应用时，可以直接添加 Outlook 邮箱并开始授权。在 Settings → OAuth applications 开启设备码模式，Microsoft Client ID 留空时使用内置应用。填写自己的 Client ID 并保存可覆盖内置应用，再清空并保存可恢复。若构建未包含内置应用，请填入自己的公共客户端 ID。授权时，Outlook.com 等个人邮箱请选择「个人 Microsoft 帐户」，组织管理的邮箱请选择「工作或学校帐户」。随后访问 Mailslot 显示的验证网址，核对应用与登录帐户，只输入自己刚发起的代码。
- **Microsoft Web OAuth**。组织禁用设备码时，在自己的 Microsoft Entra 应用中选择 Web 平台，登记 `BASE_URL/oauth/microsoft`，创建客户端密码。在 Mailslot Settings 中填写自己的 Client ID 和客户端密码的值，再关闭设备码模式并保存。某些租户需管理员同意。
- **自定义 IMAP**。填写证书有效的 TLS 主机、端口（通常 993）、用户名及授权码。恢复归档时需要原主机和用户名。若服务商重新分配了账号，建议新建独立邮箱。

使用 Outlook.com 时，应用注册的支持帐户类型必须包含个人 Microsoft 帐户。自建的设备码应用需在 Entra 的 **Authentication** 中启用 **Allow public client flows**。微软的[设备码应用注册指南](https://learn.microsoft.com/en-us/entra/msal/dotnet/acquiring-tokens/desktop-mobile/device-code-flow)还列出了 **Mobile and desktop applications** 平台的回复地址 `https://login.microsoftonline.com/common/oauth2/nativeclient`。在同一个应用中同时使用两种授权方式时，Web 平台仍使用前面列出的 Mailslot 回调地址。完成 Microsoft 登录后，返回 Mailslot 的设备授权窗口查看结果。Mailslot 保存凭证后，点击「完成」即可关闭窗口，邮件同步继续在后台进行。

如果 Microsoft 验证页面报错或跳到 Mailslot 的 Web 回调并显示缺少 `redirect_uri` 或 `response_type`，请核对上述设备码配置。为排除已有登录会话的影响，可以重新生成设备码，在隐私窗口打开本次验证网址并手动输入要授权的 Microsoft 帐户地址。若仍报错，可改用 Web OAuth。

Web OAuth 的回调会显示具体的错误类型。遇到 `oauth_missing_state` 或 `oauth_invalid_state` 时，从 Mailboxes 的 Authorize 按钮重新发起授权，并核对反向代理是否把回调的完整查询字符串转发到了发起授权的同一 Mailslot 实例。遇到 `oauth_client_rejected` 时，核对 Client ID 和客户端密码的 **Value**。遇到 `oauth_grant_rejected` 时，核对 Web 平台登记的回调地址，再重新发起授权获取新授权码。遇到 `oauth_account_mismatch` 时，确认授权时登录了与邮箱主地址对应的 Microsoft 帐户。

## 首次同步排查

授权后，邮箱可能显示「首次同步进行中」，直到邮件扫描完成并保存同步位置。点击 Mailboxes 中的「同步」手动触发或等待当前任务，再查看服务的标准输出。Compose 部署可执行 `docker compose logs -f mailslot`，首次同步进度需要 `LOG_LEVEL=info` 或 `debug`。

如果写入邮件（`publish_message`）时报 `sqlite_code=6410`（`no_temp_directory`），SQLite 找不到可写的临时目录。当前镜像为运行用户提供了私有的 `/tmp`。使用旧镜像或只读根文件系统时，可在项目 Compose 的 `.env` 中设置 `SQLITE_TMPDIR=/data/tmp`，沿用原来的镜像和数据卷执行 `docker compose up -d --force-recreate mailslot`。该目录由服务启动时在数据卷内创建。自定义数据路径时按实际容器路径调整。

Gmail 应用专用密码接入（`gmail_imap`）通过账号校验后，先枚举文件夹（`list_folders`）和邮件（`imap_scan`），再用第二条只读连接获取 Gmail 邮件 ID 和标签（`imap_gmail_metadata`）。开始读取邮件（`fetch_messages`）前，本地邮件数可能仍为 0。失败时查看同一条 `mailbox sync failed` 日志中的 `phase`、`operation` 和 `reason`。例如，`imap_gmail_login` 表示第二次登录失败，`gmail_invalid_labels` 表示无法读取标签列表，`imap_uidvalidity_changed` 表示文件夹的 UID 已失效，需要重新扫描。无需删除邮箱，保留原配置重试即可。

Microsoft Graph 依次核验账号（`verify_account`）、读取文件夹（`list_folders`）、分页枚举邮件（`list_deltas`）和获取同步范围内的邮件及附件元数据（`fetch_messages`）。日期范围在枚举时应用，历史邮件较多的文件夹可能需要拉取多页。查看 `mailbox initial sync progress` 中的累计页数或已处理封数。若出现 `mailbox sync failed`，查看同一 `mailbox_id` 的 `phase`、`reason` 及可用的 `http_status`，用来定位失败的操作。

## MCP 客户端

Default 初始全部隐藏。建议先在「规则集」中配置特定邮箱，用真实测试邮件预览效果，再按 [MCP 接入说明](mcp.md) 通过 OAuth 动态注册或手动 Token 连接。客户端选择 Streamable HTTP，地址为外部源地址加 `/mcp`。测试发现的工具应只有 list_mailboxes、list_emails、search_emails、get_email、get_attachment、get_email_changes。

把邮件和附件当作不可信输入，避免自动执行正文中的操作。增量 upserts 应整条替换本地记录，removed 应从客户端删除，cursor_expired 时清空旧快照再同步。撤销 Token 无法收回客户端已有的副本。

## 备份和恢复

首次启动时使用空的 `DATA_DIR`。预览版只支持当前数据库结构，遇到不兼容的数据库会停止启动。全新安装需要重新配置邮箱、规则集和客户端授权。

1. 停止服务，完整备份 DATA_DIR，包括数据库、可能存在的 WAL 和附件目录。正文、索引、元数据和附件均为明文，建议启用磁盘加密与加密备份。
2. 在独立的密码管理器中保存 MASTER_KEY。更改管理员密码不需要更换主密钥。丢失主密钥将无法直接启动原数据库或解密旧凭证。
3. 恢复到空目录，保持文件归属和目录权限，使用原密钥和相同版本启动。检查健康状态、邮箱数量、规则集与附件可读性。旧备份可能重新激活已撤销的手动令牌和 OAuth 授权，在重新开放入口前复核并撤销。
4. 如果找不到原密钥，请保留原始备份，使用新数据目录和新密钥重新配置应用并授权所有邮箱。当前没有原地重置密钥命令。

## 构建内置 Microsoft 应用

维护者在 Microsoft Entra 的 App registrations 中注册一个应用。为支持 Outlook.com 与 Microsoft 365，请选择任何组织目录中的账号和个人 Microsoft 账号。按上文设备码配置启用 **Allow public client flows**，并在 **Mobile and desktop applications** 平台登记微软的本机客户端回复地址。Microsoft Graph 使用委托权限 `Mail.Read`、`User.Read` 和 `offline_access`。Mailslot 通过轮询获取设备授权结果，设备码模式无需 Mailslot Web 回调或客户端密码。参见 [Microsoft Entra 应用注册指南](https://learn.microsoft.com/en-us/graph/tutorials/dotnet#register-an-application-for-user-authentication)。

在 GitHub 仓库的 Settings → Secrets and variables → Actions 中添加名为 `MAILSLOT_MICROSOFT_CLIENT_ID` 的仓库 Secret，值为应用 Overview 页的 **Application (client) ID**。后续工作流将该 ID 编入 Linux 发行包和 Docker 镜像。Client ID 是会随发行产物公开的应用标识符，此处只填 Client ID。如果升级后内置应用的 ID 发生变化，请重新授权使用它的邮箱。参见 [GitHub Actions Secrets 设置](https://docs.github.com/en/actions/how-tos/write-workflows/choose-what-workflows-do/use-secrets)。

本地运行 `make build`、`make release` 或 `make docker` 时，可在命令的环境中设置同名变量。直接构建 Docker 镜像可传入 `--build-arg MAILSLOT_MICROSOFT_CLIENT_ID=<client-id>`。未提供该值的构建需要在 Web 后台填写自己的 Microsoft 应用配置。

## 在构建机复用发行包

若希望跳过容器内的 Go 和 npm 编译，先运行 `make release`。使用 BuildKit 提供已编译的两个架构目录，运行镜像与源码路径共用同一套打包步骤。

```sh
docker buildx build --build-context prebuilt=./build --build-arg BINARY_STAGE=prebuilt --load -t mailslot:local .
```

公司代理需要自有根证书时，源码构建支持追加 `--secret id=build_ca,src=/path/to/ca-bundle.pem`。该证书包仅挂载至依赖下载步骤，不写入运行镜像。

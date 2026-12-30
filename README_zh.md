# Mailslot

[English](README.md)

![Mailslot 架构示意图](docs/medias/overview_zh.svg)

## Mailslot 是什么

Mailslot 是面向个人使用的自托管只读邮件聚合服务。你可以在同一个管理后台接入 Gmail、Outlook、Microsoft 365 或其他 IMAP 邮箱，让 AI Agent 通过统一的 Model Context Protocol（MCP）入口搜索邮件、读取正文和获取附件。

**自定义过滤规则**是 Mailslot 的核心。你无需向 Agent 暴露整个邮箱，可以为全局或单个邮箱配置有序规则集，按发件人、收件人、主题、正文、文件夹/标签或附件元数据，结合关键词、域名或正则表达式精确控制可见范围：

- **完全允许**：开放邮件全文及附件读取。
- **部分可见**：仅返回选定的元数据字段（如收取时间、发件人、主题等），静默省略正文以及验证码、重置密码等敏感内容。
- **完全隐藏**：从列表、搜索、计数和增量同步中彻底隐藏。

每个 MCP Token 或 OAuth 授权都绑定到指定规则集。内置的 `Default` 规则集在配置规则前会隐藏所有邮件。

## 使用边界

- 发信、回复、移动和删除邮件仍在原邮箱客户端中完成。Mailslot 以只读方式访问已有邮箱。
- 每个实例由单个管理员管理。规则集用于控制 MCP 客户端可以读取的内容。
- 邮件备份需单独保留。Mailslot 只同步设定范围内的邮件，邮件从上游删除或移出同步范围后，本地副本可能被清理。

## Docker Compose 快速上手

下载 `compose.yaml` 和 `.env.example`，并生成主密钥：

```sh
mkdir mailslot && cd mailslot
curl -sLO https://raw.githubusercontent.com/yuudi/mailslot/master/compose.yaml
curl -sLo .env https://raw.githubusercontent.com/yuudi/mailslot/master/.env.example
docker compose run --rm mailslot generate-key
```

将生成的密钥填入 `.env` 的 `MASTER_KEY`，再设置 `ADMIN_PASSWORD`，然后启动服务：

```sh
docker compose up -d
```

打开 <http://localhost:8080>，使用 `admin` 登录。远程访问、邮箱授权和备份见[部署文档](docs/deployment.md)。

## 从源码编译和启动

需要 Go 1.26+、Node.js 24、npm 和 Make。在仓库根目录执行：

```sh
make build
cp .env.example .env
./build/mailslot generate-key
```

将生成的密钥填入 `MASTER_KEY`，设置 `ADMIN_PASSWORD`，并在本机使用时将 `LISTEN_ADDR` 设为 `127.0.0.1:8080`。运行 `./build/mailslot`，打开 <http://localhost:8080>，使用 `admin` 登录。

前后端联调、测试和发行构建见[开发文档](docs/development.md)。连接 Agent 的步骤见 [MCP 接入文档](docs/mcp.md)。

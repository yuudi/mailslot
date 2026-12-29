# Mailslot

[English](README.md)

## Mailslot 是什么

Mailslot 是面向个人使用的自托管只读邮件聚合服务。你可以在同一个管理后台接入 Gmail、Outlook、Microsoft 365 或其他 IMAP 邮箱。AI Agent 通过统一的 Model Context Protocol（MCP）入口搜索邮件、读取正文和获取附件。每个 Agent 能看到哪些邮箱、邮件和字段，由规则集决定。

**当前为开发预览版。** 建议先用测试邮箱试用。内置的 `Default` 规则集在配置规则前会隐藏所有邮件。

## 使用边界

- 发信、回复、移动和删除邮件仍在原邮箱客户端中完成。Mailslot 以只读方式访问已有邮箱。
- 每个实例由单个管理员管理。规则集用于控制 MCP 客户端可以读取的内容。
- 邮件备份需单独保留。Mailslot 只同步设定范围内的邮件，邮件从上游删除或移出同步范围后，本地副本可能被清理。

## Docker Compose 快速上手

首次部署需要 Docker、Compose 插件和 `curl`。以下命令会将配置文件下载到新目录，拉取预构建镜像 `ghcr.io/yuudi/mailslot:latest`，并生成主密钥。

```sh
mkdir -p mailslot
cd mailslot
umask 077
curl -fsSL https://raw.githubusercontent.com/yuudi/mailslot/master/compose.yaml -o compose.yaml &&
  (test -e .env || curl -fsSL https://raw.githubusercontent.com/yuudi/mailslot/master/.env.example -o .env) &&
  docker compose pull &&
  docker compose run --rm --no-deps mailslot generate-key
```

将生成的密钥填入 `.env` 的 `MASTER_KEY`，再单独设置 `ADMIN_PASSWORD`，然后在同一目录启动服务。

```sh
docker compose up -d
```

打开 <http://localhost:8080>，使用 `admin` 登录。远程访问、邮箱授权和备份见[部署文档](docs/deployment.md)。

## 从源码编译和启动

需要 Go 1.26 或更新版本、Node.js 24、npm 和 Make。在仓库根目录执行以下命令。当前版本要求数据库版本为 3。旧版数据库不会自动迁移，升级前请先备份。使用已有的版本 3 数据库时，沿用原来的 `MASTER_KEY`，跳过密钥生成。

```sh
make build
umask 077
test -e .env || cp .env.example .env
./build/mailslot generate-key
```

将生成的密钥填入 `MASTER_KEY`，设置 `ADMIN_PASSWORD`，并在本机使用时将 `LISTEN_ADDR` 设为 `127.0.0.1:8080`。运行 `./build/mailslot`，打开 <http://localhost:8080>，使用 `admin` 登录。

前后端联调、测试和发行构建见[开发文档](docs/development.md)。连接 Agent 的步骤见 [MCP 接入文档](docs/mcp.md)。

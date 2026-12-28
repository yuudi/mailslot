# Mailslot 开发指南

需要 Go 1.26 或更新版本、Node.js 24、npm 和 Make。后端位于 `server/`，Svelte 管理后台位于 `web/`。

## 编译和启动

在仓库根目录执行以下命令，已有 `.env` 时跳过复制步骤。已有数据库时沿用其主密钥。

```sh
make build
umask 077
test -e .env || cp .env.example .env
./build/mailslot generate-key
```

`make build` 会用 `npm ci` 安装前端依赖，执行 Svelte 类型检查，构建前端，并将产物内嵌到 `build/mailslot`。也可以运行 `make web` 单独更新前端产物。

将生成的密钥填入 `.env` 的 `MASTER_KEY`，设置独立的 `ADMIN_PASSWORD`，并将 `LISTEN_ADDR` 设为 `127.0.0.1:8080`。从仓库根目录运行 `./build/mailslot`，打开 <http://localhost:8080>，使用 `admin` 登录。应用从当前工作目录读取 `.env`，同名环境变量优先。配置项见[部署文档](deployment.md)。

## 前后端联调

在 `server/` 目录准备开发用的 `.env`。可将仓库根目录的 `.env.example` 复制到该目录，设置 `ADMIN_PASSWORD`、`MASTER_KEY` 和 `LISTEN_ADDR=127.0.0.1:8080`。使用默认的相对 `DATA_DIR` 时，联调数据存放在 `server/data/`。生成开发密钥可在 `server/` 运行 `go run . generate-key`。

在第一个终端从仓库根目录启动后端。

```sh
cd server
go run .
```

在第二个终端从仓库根目录启动 Vite。

```sh
cd web
npm ci
npm run dev
```

打开 Vite 输出的地址进行界面开发。Vite 将 `/api`、`/oauth` 和 `/mcp` 转发到 `127.0.0.1:8080`。验证 OAuth 流程时，通过后端地址访问内嵌页面，让浏览器入口与 `BASE_URL` 一致。

## 测试

- 在仓库根目录运行 `make test`，执行前端类型检查和构建，以及 Go 静态检查和竞态测试。
- 先在仓库根目录运行 `make build`，再进入 `web/` 运行 `npm run test:ui`，用 Chromium 测试内嵌界面。默认使用 `/usr/bin/chromium`，可通过 `CHROMIUM_PATH` 指定其他浏览器路径。

## 发行构建

在仓库根目录运行 `make release`，将 Linux AMD64 和 ARM64 的压缩包及 `SHA256SUMS` 写入 `build/`。使用 `make docker` 可以构建本地 `mailslot:local` 镜像。准备好 `.env` 后，运行 `MAILSLOT_IMAGE=mailslot:local docker compose up -d --pull never` 启动该镜像。内置 Microsoft 应用和复用预编译产物的配置见[部署文档](deployment.md)。

项目设计和验收记录见[系统设计](design.md)与[验收进度](progress.md)。

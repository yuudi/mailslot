# Mailslot — 个人邮件聚合与 MCP 服务

```mermaid
flowchart TD
    gmail["Gmail"] --> mailslot["Mailslot"]
    outlook["Outlook"] --> mailslot

    mailslot --> personal["个人邮件"]
    mailslot --> work["工作邮件"]

    personal --> agent_1["个人Agent 1"]
    personal --> agent_2["个人Agent 2"]
    work --> shared_agent_1["工作Agent"]

    repository["共享代码仓库"] ----> shared_agent_1
```


面向个人自托管的只读邮件聚合服务。用一个管理后台接入多个邮箱，通过角色和字段规则控制不同 AI Agent 在同一个 MCP 地址能读到的内容。

**当前为开发预览版**。请先用测试邮箱验证授权、同步与数据隔离，再考虑接入敏感邮件。内置 Default 角色默认隐藏全部邮件。

## 从源码启动

需要 Go 1.26、Node.js 24、npm 和 Make。

```sh
make build
cp .env.example .env
chmod 600 .env
./build/mailslot generate-key
```

将输出填入 `.env` 的 `MASTER_KEY`，另外设置独立的 `ADMIN_PASSWORD`。执行 `./build/mailslot`，打开 <http://localhost:8080> 以 `admin` 登录。前端已内嵌，运行时无需 Node.js。默认监听所有网卡，单机使用建议设置 `LISTEN_ADDR=127.0.0.1:8080`。

在后台添加邮箱，检查同步状态。配置角色并预览邮件的可见字段。将 Streamable HTTP 客户端指向 `http://localhost:8080/mcp`。支持 OAuth 动态注册的客户端可直接发起连接，在浏览器中登录 Mailslot 并选择角色。也可以在「MCP 接入」生成手动令牌，设置请求头 `Authorization: Bearer <token>`。不要将令牌放在 URL 中。远程使用请配置 HTTPS 和 `BASE_URL`。

## 开发和验证

- `make test` 执行前端类型检查与构建、Go 静态检查和竞态测试。
- `make release` 将 Linux AMD64、ARM64 压缩包和校验和写入 `build/`。
- 分开开发时在 `server/` 目录准备环境变量并运行 `go run .`，在 `web/` 运行 `npm ci && npm run dev`。Vite 代理到本机 8080 端口。
- [MCP 接入和示例](docs/mcp.md) · [部署、服务商授权及备份](docs/deployment.md) · [设计与验收计划](docs/plan.md)

# Mailslot

[简体中文](README_zh.md)

## What Mailslot is

Mailslot is a self-hosted, read-only mail aggregator for personal use. Connect Gmail, Outlook, Microsoft 365, or other IMAP mailboxes in one admin dashboard. AI agents can search mail and retrieve messages and attachments through a shared Model Context Protocol (MCP) endpoint. Rule sets determine which mailboxes, messages, and fields each agent can see.

**Development preview.** Start with a test mailbox. The built-in `Default` rule set hides all mail until you configure its rules.

## Scope limits

- Use your existing mail client to send, reply to, move, or delete messages. Mailslot reads mail from your existing providers.
- Each installation has one administrator. Rule sets control what MCP clients can read.
- Keep separate backups of your mail. Mailslot syncs mail within the configured scope, and local copies can be removed when messages are deleted upstream or fall outside that scope.

## Docker Compose quick start

For a fresh installation, use Docker with the Compose plugin and `curl`. Download the configuration into a new directory, pull the prebuilt `ghcr.io/yuudi/mailslot:latest` image, and generate a master key.

```sh
mkdir -p mailslot
cd mailslot
umask 077
curl -fsSL https://raw.githubusercontent.com/yuudi/mailslot/master/compose.yaml -o compose.yaml &&
  (test -e .env || curl -fsSL https://raw.githubusercontent.com/yuudi/mailslot/master/.env.example -o .env) &&
  docker compose pull &&
  docker compose run --rm --no-deps mailslot generate-key
```

Paste the generated key into `MASTER_KEY` and set a separate `ADMIN_PASSWORD` in `.env`. Then start the service from the same directory.

```sh
docker compose up -d
```

Open <http://localhost:8080> and sign in as `admin`. For remote access, mailbox authorization, and backups, see the [deployment guide](docs/deployment.md).

## Build and run from source

Install Go 1.26 or later, Node.js 24, npm, and Make. Run these commands from the repository root. This build requires database schema version 3. Back up earlier databases before upgrading. There is no automatic migration. For an existing v3 database, keep its original `MASTER_KEY` and skip key generation.

```sh
make build
umask 077
test -e .env || cp .env.example .env
./build/mailslot generate-key
```

Paste the generated key into `MASTER_KEY`, set `ADMIN_PASSWORD`, and set `LISTEN_ADDR=127.0.0.1:8080` in `.env` for local use. Run `./build/mailslot` and sign in as `admin` at <http://localhost:8080>.

See the [development guide](docs/development.md) for frontend and backend development, tests, and release builds. See the [MCP guide](docs/mcp.md) to connect an agent.

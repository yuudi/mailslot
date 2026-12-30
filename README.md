# Mailslot

[简体中文](README_zh.md)

![Mailslot overview](docs/medias/overview.svg)

## What Mailslot is

Mailslot is a self-hosted, read-only mail aggregator for personal use. Connect Gmail, Outlook, Microsoft 365, or other IMAP mailboxes in one admin dashboard, and let AI agents search mail and retrieve messages and attachments through a shared Model Context Protocol (MCP) endpoint.

**Custom filtering rules** are at the core of Mailslot. Instead of exposing your entire inbox to an agent, you define ordered rule sets—globally or per mailbox—matching on sender, recipient, subject, body, folder/label, or attachments using keywords, domains, or regex:

- **Allow**: expose the full message, body, and attachments.
- **Partial**: expose only selected metadata fields (such as timestamp, sender, or subject) while silently omitting the body and sensitive content like verification codes or password resets.
- **Deny**: hide matching messages completely from lists, search, counts, and sync.

Each MCP token or OAuth grant is bound to a rule set. The built-in `Default` rule set hides all mail until you configure its rules.

## Scope limits

- Use your existing mail client to send, reply to, move, or delete messages. Mailslot reads mail from your existing providers.
- Each installation has one administrator. Rule sets control what MCP clients can read.
- Keep separate backups of your mail. Mailslot syncs mail within the configured scope, and local copies can be removed when messages are deleted upstream or fall outside that scope.

## Docker Compose quick start

Download `compose.yaml` and `.env.example`, then generate a master key:

```sh
mkdir mailslot && cd mailslot
curl -sLO https://raw.githubusercontent.com/yuudi/mailslot/master/compose.yaml
curl -sLo .env https://raw.githubusercontent.com/yuudi/mailslot/master/.env.example
docker compose run --rm mailslot generate-key
```

Paste the generated key into `MASTER_KEY` and set `ADMIN_PASSWORD` in `.env`, then start the service:

```sh
docker compose up -d
```

Open <http://localhost:8080> and sign in as `admin`. For remote access, mailbox authorization, and backups, see the [deployment guide](docs/deployment.md).

## Build and run from source

Requires Go 1.26+, Node.js 24, npm, and Make. From the repository root:

```sh
make build
cp .env.example .env
./build/mailslot generate-key
```

Paste the generated key into `MASTER_KEY`, set `ADMIN_PASSWORD`, and set `LISTEN_ADDR=127.0.0.1:8080` in `.env` for local use. Run `./build/mailslot` and sign in as `admin` at <http://localhost:8080>.

See the [development guide](docs/development.md) for frontend and backend development, tests, and release builds. See the [MCP guide](docs/mcp.md) to connect an agent.

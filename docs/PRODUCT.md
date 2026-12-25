# Product overview

## What opendray is

opendray is a self-hosted service that runs AI coding CLIs on a machine you own and lets you drive them remotely. One Go binary serves a web admin and a REST + WebSocket API, spawns each CLI in its own pseudo-terminal, and keeps the session running whether or not a client is attached. State lives in your Postgres database.

It runs the vendor's real CLI with tool use and file access on the host. It is not a chat UI in front of a model API.

Supported CLIs ship as JSON descriptors in `internal/catalog/builtin/`: Claude Code, Codex, Antigravity, Grok Build, OpenCode, Muse, and a plain shell.

## Who it is for

- **Solo developer with an always-on machine.** Wants agent sessions to survive laptop sleep and to check on them from a phone.
- **Small-team lead.** Pools a few provider accounts, gives teammates their own logins, and watches usage per account.
- **Integrator.** Needs an agent runtime (session lifecycle, PTY handling, memory, notifications) behind an API and does not want to build one.

## Core use cases

1. Start a long agent task, disconnect, and reattach later with the transcript intact.
2. Get a notification when a session goes idle or needs an approval, and reply from chat to send the next prompt.
3. Spread sessions across several logged-in accounts and switch a live session to another account without losing the conversation.
4. Share facts and project context across sessions and across CLIs through the memory layer.
5. Create and control sessions from another application through scoped API keys and event subscriptions.
6. Inspect a project's files, git state and databases from the session view.

## Main surfaces

| Surface | What it does | Code |
| --- | --- | --- |
| Web admin | React app embedded in the binary at `/admin/`. Terminal, session management, accounts, settings. | `app/web`, `internal/web` |
| Mobile app | Flutter app for iOS and Android with a longer-lived login. | `app/mobile` |
| Chat channels | Telegram, Slack, Discord, Feishu/Lark, DingTalk, WeCom, WeChat, and a Bridge adapter for custom transports. Sessions notify and replies feed back in. | `internal/channel` |
| Integrations | External apps register, receive an API key with scopes, call the same API as the admin, subscribe to events, and can be reverse-proxied. Calls are logged. | `internal/integration` |
| Memory | Facts, journals, goals and knowledge pages stored in Postgres and exposed to agents as an MCP server attached at spawn. Embeddings come from a local or self-chosen endpoint, with a keyword fallback. | `internal/memory`, `cmd/opendray/mcp_memory.go` |
| Database tool | Per-project connections to PostgreSQL, MySQL/MariaDB and SQLite with a schema browser, row editing and a SQL console, also exposed as an MCP server. | `internal/dbtool` |
| CLI | `opendray serve`, `migrate`, `update`, `start/stop/status`, `doctor`, `recover-key` and the MCP subcommands. | `cmd/opendray` |

Multi-user support adds operator logins with an `admin` or `member` role. Round Table (several providers in one thread) and Canvas are marked experimental or beta in the code.

## Non-goals

- **Not a hosted service.** There is no opendray cloud and no telemetry.
- **Not a sandbox.** Sessions run as the gateway's OS user with that user's files and credentials. Roles gate the API and do not isolate users from each other. See [THREAT_MODEL.md](THREAT_MODEL.md).
- **Not a container deployment.** The CLIs share host state such as `~/.claude` and the ssh-agent, so Docker is not a supported deploy path for v2.x.
- **Not a model gateway.** opendray does not proxy or meter model API calls. Inference is whatever the CLI does with the operator's own account.
- **Not a replacement for the CLIs.** It adds persistence, remote access and shared context around them and follows their behaviour.
- **Not directly internet-facing.** It expects a TLS reverse proxy or tunnel in front.

## Product principles

1. **The session outlives the client.** Disconnects, sleep and restarts should not lose work.
2. **Your infrastructure, your data.** One binary plus Postgres. Transcripts, memory and embeddings stay on your network.
3. **Use the real CLI.** New providers are descriptor files. Provider-specific logic stays in adapters and out of the core.
4. **One API for every client.** Web, mobile, chat and integrations use the same REST and WebSocket endpoints.
5. **Every surface is two-way.** A surface that can show a session can also send input to it.
6. **Works with no extra setup.** Features degrade instead of failing: memory falls back to keyword search without an embedding model, and optional subsystems stay inert until configured.
7. **Safe defaults at the edge, operator choice past it.** Loopback bind, logins rejected until a password exists, integration sessions excluded from shared memory by default. What an agent may do on the host is the operator's decision.
8. **Generic over tool-specific.** Host tools reach sessions through generic mechanisms such as `[session.env]` and MCP injection, without code for each tool.

For security policy and reporting see [SECURITY.md](../SECURITY.md).

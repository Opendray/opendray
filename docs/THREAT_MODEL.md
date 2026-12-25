# Threat model

This document describes what opendray protects, where its trust boundaries are, which controls exist in the code, and which risks remain. It is written from a read of the source at commit `bc9c191a`. File references use `path:line` against that commit.

[SECURITY.md](../SECURITY.md) remains the disclosure policy: how to report a vulnerability, supported versions, and the deployment checklist. This document is the analysis behind it. Report issues through the channels in SECURITY.md, not as public issues against this file.

Items marked **unverified** were not confirmed in code during this review.

## Summary

opendray is a remote-control service for a shell. Anyone who can create or type into a session can run commands as the OS user that runs the gateway. Every other control in this document limits who can reach that capability. None of them limits what a session can do once it is running.

## Assets

| ID | Asset | Where it lives |
| --- | --- | --- |
| A1 | Host shell, as the gateway's OS user | PTY sessions spawned by `internal/session/manager.go:1101-1118` |
| A2 | Provider credentials and accounts (Claude, Codex, Antigravity, Grok, OpenCode, Muse) | Files on the host and per-account config dirs. Claude OAuth tokens are files with mode 600, injected into the session as env vars (`internal/cliacct/cliacct.go:1-8`) |
| A3 | Postgres database | Sessions, transcripts, users, integrations, channels, memory, audit and call logs |
| A4 | Operator credentials and bearer tokens | Admin keyfile `~/.opendray/secrets/admin.key` (`internal/auth/keyfile.go:12`), `users` table, in-memory token map (`internal/auth/auth.go:81-82`) |
| A5 | Integration API keys | bcrypt hash in the DB (`internal/integration/apikey.go:11-31`). Plaintext copies of the system keys on disk, for example `~/.opendray/memory.key` (`internal/app/app.go:2105-2107`) |
| A6 | Memory store and knowledge pages | Postgres. Content is injected into future sessions |
| A7 | Channel bot tokens and webhook secrets | `channels.config` JSON (`internal/channel/secrets.go:43-51`) |
| A8 | Backup passphrase and backup files | `OPENDRAY_BACKUP_KEY` or key file (`internal/backup/keyfile.go:6-7`). The same key encrypts secret fields at rest |
| A9 | External database credentials (dbtool) | `password_enc` column (`internal/dbtool/store.go:50-65`) |
| A10 | MCP secrets vault | AES-GCM file, key in the OS keychain (`internal/mcp/secrets.go:23-29`) |

## Actors

| ID | Actor | Trust |
| --- | --- | --- |
| P1 | Primary admin | Full. Owns the host |
| P2 | Additional operators, role `admin` or `member` | Trusted with a host shell. Roles gate API routes only (`internal/auth/users.go:16-20`) |
| P3 | Integration (external app with an API key) | Intended to be limited by scopes. See G1 |
| P4 | Chat participant on a connected channel | Untrusted unless on the owner allowlist |
| P5 | The AI agent inside a session | Runs with A1. Its input includes untrusted content (web pages, repo files, memory) |
| P6 | Network attacker (LAN, internet, or on-path) | Untrusted |
| P7 | Other local users and processes on the host | Untrusted. Same-UID processes are equivalent to P5 |
| P8 | Third-party platforms (chat providers, model providers, tunnel provider) | Trusted for availability and for the content they relay |

## Trust boundaries

### B1. Browser and mobile app to gateway

Threats: credential guessing, token theft, cross-site WebSocket hijacking, privilege escalation from `member` to `admin`.

Controls:

- All `/api/v1` routes except login, the bridge WebSocket and channel webhooks sit behind auth middleware (`internal/app/app.go:1576-1578`, `1584-1585`, `1640-1641`).
- Login rejects everything when no admin credential is configured (`internal/auth/auth.go:105-116`, `149-158`).
- Keyfile and users-table passwords are bcrypt. A failed lookup still runs a bcrypt compare so timing does not reveal usernames (`internal/auth/auth.go:185-209`, `internal/auth/keyfile.go:231-245`).
- Tokens are 32 random bytes, held only in memory, with an absolute TTL of 24h (web) or 30d (mobile) (`internal/auth/auth.go:34-38`, `474-480`). A restart invalidates all of them.
- Changing credentials requires the current password and revokes existing tokens (`internal/auth/auth.go:263-297`). Disabling or re-roling a user revokes that user's tokens (`internal/auth/auth.go:239-250`).
- Admin-only routes (users, integration registry, settings, backups, self-update, audit, MCP and skills vaults) are gated by `RequireAdmin` (`internal/auth/auth.go:430-440`, `internal/app/app.go:1603-1630`).
- Browser-facing WebSockets check `Origin` (`internal/wsutil/origin.go:32-69`, `internal/session/handler.go:201`).
- The request log records the path without the query string, so `?token=` is not written by opendray's own logger (`internal/gateway/middleware.go:21`).
- The mobile app stores secrets in the platform keystore (`app/mobile/lib/core/storage/secure_store.dart`).

Gaps:

- **G4. No login rate limit or lockout.** `/auth/login` and `/auth/mobile-login` have no throttle (`internal/auth/handler.go:35-36`, `72-98`). Failed logins are published as events only (`internal/auth/auth.go:489-504`). Minimum password length is 8 (`internal/auth/keyfile.go:204`).
- **G9. Bearer token in the WebSocket query string.** Required because browsers cannot set headers on the handshake (`internal/auth/auth.go:463-472`). A reverse proxy or tunnel in front of opendray may log full URLs.
- **G10. The Origin check accepts any private or loopback origin** (`internal/wsutil/origin.go:59-66`). A page served from another host on the same LAN passes the check. The token is still required.
- **G5. `member` is not an isolation boundary.** A member can create sessions, read and write files through `/fs` with a caller-supplied root (`internal/fs/handler.go:618-640`), and use the reverse proxy (`internal/app/app.go:1587-1588`). Session ownership is a list filter, not an access check (`internal/session/handler.go:344-359`). A member can therefore read the admin keyfile hash, the backup key file, and other operators' sessions.
- A config-sourced admin password is stored and compared as plaintext (`config.example.toml:22`, `internal/auth/keyfile.go:243-260`). The keyfile path stores bcrypt.
- Where the web admin keeps its token in the browser is **unverified**.

### B2. Reverse proxy or tunnel to gateway

Threats: exposure of an unencrypted listener, spoofed client IP, URL logging upstream.

Controls:

- Default bind is loopback (`config.example.toml:7`).
- Forwarded-IP headers (`CF-Connecting-IP`, `X-Forwarded-For`, `X-Real-IP`) are honoured only when the direct peer is loopback (`internal/gateway/realip.go:16-27`). A LAN peer keeps its socket address.
- The client IP is used for logs and the `X-OpenDray-Forwarded-For` header sent to proxied integrations, not for authorization (`internal/gateway/realip.go:9-15`, `internal/integration/proxy.go:91`).
- Request timeout of 60s and a 10s header-read timeout (`internal/gateway/server.go:71`, `internal/app/app.go:1677`).

Gaps:

- **G8. No TLS in the gateway.** The server calls `ListenAndServe` (`internal/app/app.go:1924`). Binding to a non-loopback address without a TLS proxy sends tokens and raw PTY I/O in clear text.
- **G11. Forwarded-IP trust assumes the only loopback peer is a trusted proxy.** Any local process (including an agent in a session) that connects over loopback can set the client IP that appears in logs and in the header forwarded to integrations. A reverse proxy on a different host is not trusted, so its clients all log as the proxy's address.
- SECURITY.md still says the gateway uses chi's `middleware.RealIP` and that integration keys can use the reverse proxy (`SECURITY.md:14`, `SECURITY.md:49`). Both statements predate the current code: see `internal/gateway/realip.go` and the operator-only proxy mount at `internal/app/app.go:1587`.

### B3. Integrations to API

Threats: a leaked or over-used API key, an integration reaching sessions or data it was not meant to, SSRF through the registry.

Controls:

- Keys are `odk_live_` plus 32 random bytes, stored as bcrypt cost 12, shown once (`internal/integration/apikey.go:11-31`). Rotation clears the verification cache (`internal/integration/service.go:228-238`).
- Disabled integrations fail verification (`internal/integration/service.go:263-266`, `274`).
- Scope checks exist on: event subscription (`internal/integration/events.go:75`), memory (`internal/memory/handler.go:140-148`), project search (`internal/memquery/handler.go:54`), dbtool (`internal/dbtool/handler.go:208-220`), and provider config and update (`internal/catalog/handler.go:26-43`).
- Memory management routes and global-scope writes reject integration keys regardless of scope (`internal/memory/handler.go:46-68`, `150-161`).
- An integration lists only its own sessions, and operators do not see integration sessions in their list (`internal/session/handler.go:361-383`).
- Session origin is taken from the authenticated principal, never the request body (`internal/session/handler.go:256-262`, `internal/session/session.go:229-234`).
- Permission mode, MCP servers and system prompt for integration sessions come only from the integration row. Matching CLI flags are stripped from request args (`internal/session/manager.go:1071-1085`, `2300-2313`, `internal/session/muse_args.go:92-114`).
- Sessions created by an integration default to memory policy `none` (`internal/integration/integration.go:36-53`).
- Every integration request is recorded in the call log (`internal/app/app.go:1642`).
- Registering, editing and rotating integrations is admin-only (`internal/app/app.go:1606`). The reverse proxy is operator-only and strips the caller's `Authorization` header before forwarding (`internal/app/app.go:1587`, `internal/integration/proxy.go:94`).

Gaps:

- **G1. Scopes are not enforced on most routes.** Sessions, channels, provider accounts, project docs, cortex, round table and canvas are mounted in the dual-auth group with no scope check (`internal/app/app.go:1640-1668`). Any valid integration key, whatever its scopes, can create a session and write to its stdin (`internal/session/handler.go:216-236`, `434-446`). That is a host shell. `docs/integration-guide.md:136` states this, and the package comment marks per-route enforcement as deferred (`internal/integration/integration.go:15-17`).
- **G2. No per-session authorization.** `get`, `input`, `stream`, `buffer`, `history`, `stop` and `remove` look a session up by id and do not check the caller (`internal/session/handler.go:385-446`, `489-506`). The list filter in the controls above is the only separation between integrations, and between integrations and operators.
- **G3. Channel secrets are returned over REST.** `GET /channels` returns each channel's `config` after the store decrypts it (`internal/channel/store.go:59`, `76`, `internal/channel/hub.go:1438-1451`, `1469-1490`). The route has no role or scope check (`internal/channel/handler.go:25-36`), so any integration key or member login can read bot tokens.
- Session args for integration sessions are filtered by a denylist of known flags. Other flags pass through, and the `shell` provider is not restricted for integrations.
- `base_url` is validated only for having a scheme and host (`internal/integration/service.go:355`). The health prober and the proxy will contact any address an admin registers, including internal ones (`internal/integration/health.go:121`, `internal/integration/proxy.go:64`).
- Integration WebSockets accept any Origin by design (`internal/integration/events.go:42`).

### B4. Chat channels to hub

Threats: a stranger messaging the bot and reaching a session's stdin, forged webhook events, bot token theft.

Controls:

- Inbound messages pass a sender gate before they are stored or routed. Denied messages are dropped silently and published as `channel.inbound_denied` (`internal/channel/hub.go:403-423`).
- The gate uses the per-channel `owner_user_ids` allowlist first, then the `OPENDRAY_CONTROL_OWNER` env value, and fails closed when either is set (`internal/channel/hub.go:173-187`, `internal/app/channel_commands.go:24-44`).
- Destructive control buttons route through a confirm step (`internal/channel/controls.go:45-60`).
- Feishu webhooks check the verification token and support encrypted payloads (`internal/channel/feishu/feishu.go:235-272`).
- Bridge adapters authenticate with a per-channel token on connect (`internal/channel/bridge/handler.go:94-107`).
- Channel secret fields are encrypted at rest with the backup cipher when backups are armed (`internal/channel/secrets.go:8-18`, `43-51`).

Gaps:

- **G6. The sender gate is open by default.** With no `owner_user_ids` and no `OPENDRAY_CONTROL_OWNER`, every sender is accepted (`internal/channel/hub.go:186`) and plain text goes to a session's stdin (`internal/channel/hub.go:167-170`). A Telegram bot accepts direct messages from anyone.
- **G7. The allowlist only understands Telegram.** Both gates read the `tg_user_id` metadata key (`internal/channel/hub.go:180`, `internal/app/channel_commands.go:41`), which only the Telegram adapter sets (`internal/channel/telegram/telegram.go:508`, `557`). On other channel kinds the result is either open (nothing configured) or deny-all (something configured).
- Feishu verification is skipped when no token is configured, and the comparison is not constant-time (`internal/channel/feishu/feishu.go:256`, `269`). The webhook route is public (`internal/app/app.go:1578`).
- The bridge token has no entry in the at-rest encryption list, so it stays plaintext in the DB (`internal/channel/secrets.go:43-51`, `internal/channel/bridge/bridge.go:40-41`). Lookup is a map read, not a constant-time compare (`internal/channel/bridge/bridge.go:81-84`).
- When backups are not armed, all channel secrets are plaintext in the DB (`internal/channel/secrets.go:14-15`).
- Session output is relayed to the chat platform, which then holds whatever the agent printed.
- Inbound authentication for DingTalk, WeCom, WeChat, Slack and Discord is **unverified**.

### B5. Sessions to host

Threats: an agent acting on injected instructions, unattended tool approval, credential exposure to the agent, one session reading another's data.

Controls:

- Each session is a separate process in its own PTY, started in the requested working directory (`internal/session/manager.go:1101-1118`).
- Optional git worktree isolation per session (`internal/session/session.go:217-223`). This separates working trees, not privileges.
- Integration sessions use the permission mode set on the integration row. The default leaves the provider's approval flow in place (`internal/integration/integration.go:64-102`).
- A session stalled on an approval prompt raises `session.attention` so an operator is told (`internal/session/pump.go:116-127`).
- Uploaded attachments are written with mode 0600 in a 0700 directory under a random name (`internal/session/handler.go:613-625`).
- The systemd unit runs as a dedicated user with `NoNewPrivileges`, `ProtectSystem=strict` and `ProtectHome=read-only` (`deploy/systemd/opendray.service:35`, `83-86`, `110`).

Gaps:

- **R1. A session has full user-level host access.** There is no sandbox, container, or per-session UID. In bypass mode the CLI runs every tool call without approval (`internal/catalog/adapter.go:1848-1877`). Operators can also select bypass in provider config (`internal/catalog/adapter.go:1880-1895`). The README states that Docker isolation is not supported (`README.md:110`).
- **R2. Sessions inherit the gateway's environment.** The child env is built from `os.Environ()` with no filtering (`internal/session/manager.go:1106-1107`). Secrets passed to the gateway as env vars (`OPENDRAY_ADMIN_PASSWORD`, `OPENDRAY_BACKUP_KEY`, the database URL) are readable by every agent. `[session.env_files]` values are injected into every session on purpose (`config.example.toml:140`).
- **R3. All sessions share one OS user.** A session can read other accounts' provider tokens, `~/.opendray/memory.key`, the admin keyfile, the backup key file, and other sessions' files. Multi-user and multi-account features do not change this (`internal/auth/users.go:19-20`).
- **R4. Approval prompts are detected by screen-scraping.** Detection is two regular expressions matched against the virtual terminal for Claude's dialog wording (`internal/session/attention.go:19-45`). A change in the CLI's wording, or another provider's prompt, is not detected, and the session then looks idle. Text printed by a tool that matches the pattern raises a false prompt. opendray does not mediate the approval itself. The answer is keystrokes written to stdin by whoever can reach the session.
- **R5. Prompt injection.** Agents read repository files, web content, memory and chat messages. With bypass or auto mode, injected instructions execute with A1. opendray has no control for this beyond the provider's own.
- Auto mode delegates approval to the provider's classifier and exists only for Claude (`internal/catalog/adapter.go:1863-1877`).

### B6. MCP clients to memory and dbtool

Threats: an agent or integration reading another project's memory or database, memory poisoning that persists into later sessions, key extraction from MCP config.

Controls:

- The memory MCP server is a subprocess that calls the REST API with an integration key (`cmd/opendray/mcp_memory.go:26`, `125-135`). The auto-registered key holds `session:read`, `memory:read` and `memory:write` only (`internal/app/app.go:2117-2128`).
- Global-scope writes and all destructive memory routes need an operator login (`internal/memory/handler.go:58-68`, `150-161`, `319-329`).
- Integration-origin sessions do not write durable memory unless the integration is set to `quarantine` or `full` (`internal/integration/integration.go:36-53`).
- dbtool binds non-operator callers to the project cwd, and keys with `db:signed` must present an HMAC of the cwd, compared in constant time (`internal/dbtool/handler.go:115-194`).
- dbtool classifies statements conservatively and runs reads in a server-side read-only transaction. Writes need `db:write` (`internal/dbtool/classify.go:9-21`, `internal/dbtool/handler.go:410`). Per-statement timeout and row caps are configurable (`config.example.toml:102-103`).
- dbtool passwords are encrypted at rest when backups are armed (`internal/dbtool/store.go:22-25`, `215-225`).

Gaps:

- The memory key is written into each session's MCP config and cached in plaintext on disk (`internal/app/app.go:2103-2107`). Combined with G1 it works on session and channel routes, not only memory routes.
- **R6. Memory is a persistence channel for injected content.** Any session can write project-scope memory, and memory is injected into later sessions. The pre-write gatekeeper is off by default (`config.example.toml:79`).
- Whether a `memory:read` key is limited to its own project scope is **unverified**. The scope key appears to be caller-supplied.
- Providers whose MCP config is global rather than per-session cannot carry the signed cwd, so dbtool project isolation for them relies on the caller sending an honest cwd (`internal/dbtool/handler.go:128-131`).
- dbtool's "admin" check is any operator login, including `member` (`internal/dbtool/handler.go:104-113`, `internal/integration/middleware.go:55-60`).

### Data at rest

Controls: backups use AES-256-GCM with a PBKDF2-HMAC-SHA256 key at 200,000 iterations (`internal/backup/cipher.go:44-46`, `102-110`). The same cipher wraps channel secrets, dbtool passwords and OpenCode account credentials.

Gaps:

- The PBKDF2 salt is a fixed string shared by all installs (`internal/backup/cipher.go:38-44`). The code comment records a planned move to a per-install salt.
- Field encryption is off until backups are armed. Until then the secrets above are plaintext in Postgres.
- Session transcripts and memory are stored unencrypted in Postgres. Database TLS depends on the operator's DSN (`config.example.toml` uses `sslmode=disable` for a local database).

## Gaps by priority

| ID | Gap | Reference |
| --- | --- | --- |
| G1 | Integration scopes are not enforced on session, channel, account and other routes | `internal/app/app.go:1640-1668`, `docs/integration-guide.md:136` |
| G2 | No per-session authorization on get, input, stream, stop, remove | `internal/session/handler.go:385-446` |
| G3 | Channel bot tokens returned in plaintext to any authenticated principal | `internal/channel/hub.go:1469-1490`, `internal/channel/handler.go:25-36` |
| R2 | Sessions inherit the gateway's full environment | `internal/session/manager.go:1106-1107` |
| G6 | Channel sender gate is open unless an owner is configured | `internal/channel/hub.go:178-187` |
| G7 | Sender allowlist only works for Telegram | `internal/channel/hub.go:180` |
| G4 | No login rate limit or lockout | `internal/auth/handler.go:72-98` |
| R1 | Sessions have full user-level host access. Bypass mode removes approval | `internal/catalog/adapter.go:1848-1877` |
| R4 | Approval prompts detected by screen-scraping, Claude only | `internal/session/attention.go:27-45` |
| G5 | `member` role and session ownership are not isolation | `internal/auth/users.go:16-20`, `internal/session/handler.go:344-359` |
| G8 | No TLS in the gateway | `internal/app/app.go:1924` |
| G11 | Any loopback peer can set the logged client IP | `internal/gateway/realip.go:18-23` |

## Operator guidance that follows from this

1. Treat every operator login, every integration key and every allowlisted chat account as shell access to the host.
2. Keep the listener on loopback behind a TLS proxy or tunnel with its own access control.
3. Set `owner_user_ids` on every chat channel before enabling it.
4. Pass gateway secrets through files rather than environment variables where the config supports it.
5. Run opendray as a dedicated OS user on a host or VM whose contents you are willing to expose to the agents.

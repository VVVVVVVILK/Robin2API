# Robin2API

[中文](README.md) | English

`Robin2API` is a lightweight multi-protocol AI gateway built purely with the Go 1.24+ standard library. Designed for personal Google Gemini account pools, it provides multi-account scheduling, live quota probing, per-model thinking effort controls, remote `models.json` hot-sync, optional multi-turn prefix caching, three-tier dynamic outbound proxy routing, and an embedded bilingual Web Admin Console (`go:embed` single binary, zero external runtime dependencies).

> **⚠️ Important Compliance Notice**: This project is strictly for personal learning and technical research. Commercial resale, API reselling, paid deployment services, paid account boosting/top-ups, public or paid shared pools, or any use violating upstream Terms of Service or applicable laws is strictly prohibited. By downloading, compiling, or using this project, you agree to the [Disclaimer](#disclaimer) below.

- **Author**: `VILK`
- **Version**: `v1.4.0`
- **License**: [MIT License](LICENSE) (Copyright © 2026 VILK)
- **Stack**: Go 1.24+ standard library only (zero third-party runtime dependencies, `CGO_ENABLED=0`, Web Console embedded via `go:embed`)

---

## Key Features

- **Multi-Protocol AI Gateway**
  - `GET /v1/models`: Dynamically exposes available models based on enabled accounts and their confirmed subscription tiers. Supports remote `models.json` hot-sync, `gemini-helium` (with transparent `gemini-hydrogen` compatibility alias), custom model aliases, and per-model enable/disable rules.
  - `POST /v1/chat/completions`: OpenAI Chat Completions compatible (SSE streaming, non-streaming, tool/function calling, `parallel_tool_calls=false` single-tool enforcement, structured JSON output, inline UTF-8 text attachments, and multimodal image inputs).
  - `POST /v1/responses`: Bidirectional OpenAI Responses API translation (full lifecycle SSE events, `type: "custom"` text tools, `namespace.tools` mapping, bounded in-memory `previous_response_id` history, and reasoning effort controls).
  - `POST /v1/messages`: Bidirectional Anthropic Messages API translation (thinking/reasoning blocks, `disable_parallel_tool_use`, inline text `document` attachments, Tool Use / Tool Result, and SSE streaming) ready for Claude Code, Codex, and similar clients.
  - `POST /mcp`: MCP JSON-RPC 2.0 tool endpoint.
- **Multi-Account Pool & Reliability**
  - Google OAuth PKCE authorization with manual callback paste, Gemini Primary Terms acceptance, singleflight token auto-refresh, and live subscription tier & quota probing.
  - Strict tier-based model routing (`Free / Plus`, `Pro`, `Ultra`) with per-model thinking intensity (`model_efforts`, `reasoning_effort` / `thinking_level`, or `model@effort` suffix).
  - Multi-account round-robin, session stickiness, model-aware concurrency queueing, transient rate-limit retries, empty-response single retry, bounded asynchronous conversation cleanup, and optional multi-turn prefix caching.
  - Independent `vk-` client API key authentication, admin login rate limiting (with opt-in trusted proxy header support), and isolated admin sessions.
- **Three-Tier Outbound Proxy & Health Checks**
  - When manual outbound proxy is empty in Web Settings, automatically resolves in priority order: **Manual Proxy > Environment (`HTTPS_PROXY` / `HTTP_PROXY` / `ALL_PROXY`) > Windows System Proxy auto-follow > Direct**, with automatic credential redaction in logs.
  - Built-in `/healthz` (with `?strict=1` readiness checks) and `robin2api healthcheck` CLI subcommand.
- **Built-in Zero-Dependency Cloudflare Tunnel (New in v1.4.0)**
  - Pure Go HTTP/2 + Cap'n Proto implementation with zero external dependencies and no `cloudflared` binary required — works identically across Windows, Linux, macOS, and Android, and automatically routes through the gateway's outbound proxy.
  - **Quick Tunnel**: No Cloudflare account needed; one-click start in Settings provisions a temporary `https://*.trycloudflare.com` URL with real-time zero-buffered SSE streaming and one-click domain regeneration.
  - **Named Tunnel**: Paste a raw Base64 token (`eyJ...`) or full `cloudflared service install <token>` command for a persistent custom domain; tokens are redacted in logs, APIs, and UI.
  - **Secure by Default**: Requires at least one active API Key before enabling; public tunnel traffic is restricted to `/v1/*`, `/mcp`, and `/healthz` by default (Admin UI & APIs return `403`), with an opt-in override for advanced users.
- **Embedded Bilingual Web Console & Android App**
  - Default Simplified Chinese with one-click **Chinese / English** switching on both the login page and console navbar (`localStorage` persisted); includes three built-in themes: **Paper Light (default)**, **Cyber Dark**, and **Warm Retro**.
  - Covers six modules: **Overview** (with zero-dependency SVG Token Usage Statistics), **Accounts**, **Models**, **API Keys**, **Logs**, and **Settings**, plus in-app GitHub Release update notifications and full mobile / Android APK responsiveness.

---

## Quick Start

### Option 1: Prebuilt Releases

Extract the release archive for your platform and run:

- **Windows**: Double-click `start.bat` (auto-builds or starts) or run `robin2api.exe` directly
- **Linux / macOS**: Run `chmod +x robin2api && ./robin2api`
- **Android**: Install `Robin2API-v1.4.0-android-arm64.apk`, start the foreground service, and point your mobile AI client to `http://127.0.0.1:8787/v1`

By default, the gateway listens on `http://127.0.0.1:8787`. Open the Web Console in your browser to set an admin password on first launch.

### Option 2: Build from Source (Go 1.24+)

```bash
# Run static checks and all unit tests
go vet ./...
go test ./...

# Clean cross-platform builds with CGO disabled
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o robin2api.exe ./cmd/robin2api
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o robin2api ./cmd/robin2api
GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o robin2api ./cmd/robin2api
GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o robin2api ./cmd/robin2api
```

### Environment Variables

| Variable | Default | Description |
| --- | --- | --- |
| `ROBIN_HOST` | `127.0.0.1` | Bind host address |
| `ROBIN_PORT` | `8787` | Listening port |
| `ROBIN_DATA_DIR` | `./data` | Directory for persisted config and account state |
| `ROBIN_ADMIN_PASSWORD` | Empty (set via Web UI on first run) | Optional preset admin console password |
| `ROBIN_TRUST_PROXY_HEADERS` | `false` | When `1` or `true`, trusts reverse-proxy client IP headers only from loopback/private peers for admin login rate limiting |
| `ROBIN_MODELS_URL` | Repo `models.json` raw URL | Optional override URL for remote model catalog sync |
| `ROBIN_OAUTH_CLIENT_ID` | Built-in default (overridable via env or `config.json`) | Optional custom Google OAuth Client ID |
| `ROBIN_OAUTH_CLIENT_SECRET` | Built-in default (overridable via env or `config.json`) | Optional custom Google OAuth Client Secret |
| `HTTPS_PROXY` / `HTTP_PROXY` / `ALL_PROXY` | Empty | Optional environment proxy (lower priority than manual Web Settings proxy) |

### Usage Examples

```bash
# List models currently available in your account pool
curl -s http://127.0.0.1:8787/v1/models \
  -H "Authorization: Bearer vk-your-api-key"

# OpenAI Chat Completions
curl -s http://127.0.0.1:8787/v1/chat/completions \
  -H "Authorization: Bearer vk-your-api-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"gemini-neon","messages":[{"role":"user","content":"Hello"}]}'

# Anthropic Messages API
curl -s http://127.0.0.1:8787/v1/messages \
  -H "x-api-key: vk-your-api-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"gemini-neon","max_tokens":256,"messages":[{"role":"user","content":"Hello"}]}'

# Strict health check (suitable for container liveness/readiness probes)
./robin2api healthcheck --strict
```

---

## Disclaimer

1. **Personal Learning & Research Only**: This project (`Robin2API`) is provided strictly for personal study, technical exchange, and protocol interoperability research. Any form of commercial sale, API reselling, paid hosting/deployment, paid boosting/top-ups, public or paid compute-sharing pools, or illegal usage is strictly prohibited.
2. **No Official Affiliation**: This project has no affiliation, partnership, authorization, or endorsement with Google LLC, OpenAI, Anthropic, or any other upstream provider. All trademarks, product names, and service rights belong to their respective owners.
3. **Compliance & Assumption of Risk**: Accessing upstream services through unofficial clients or gateways may violate the upstream provider's Terms of Service (ToS) and may result in account restrictions, quota resets, bans, or other compliance risks. Users must comply with local laws and use this software strictly for personal purposes; all direct or indirect consequences (including account loss, data loss, or legal liability) arising from using, modifying, or misusing this project are solely borne by the user.
4. **Acceptance of Terms**: Downloading, cloning, compiling, deploying, or using any part of this project constitutes full reading, understanding, and acceptance of all terms above. If you do not agree, stop using this project immediately and delete all related files.

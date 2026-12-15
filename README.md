# MCP-Proxy

A lightweight Go-based MCP proxy that exposes multiple backend MCP servers through both Streamable HTTP (`/mcp` and per-backend `/mcp/<backend>`) and traditional Server-Sent Events (`/sse`) endpoints. It is designed as a stable replacement for the Node.js proxy used by MCP-Interceptor while also supporting modern Streamable HTTP clients.

## Features

- Aggregate tools, prompts, resources, and resource templates from multiple MCP backends (`/sse` and `/mcp`).
- Expose dedicated per-backend Streamable HTTP endpoints (`/mcp/<backend>`) with isolated sessions and original unprefixed tool, prompt, and resource names/URIs.
- Isolate backend names on aggregated endpoints using the `backend.tool` naming convention.
- Give every frontend SSE or Streamable HTTP client its own MCP server session and capability registry.
- Update connected clients through SDK list-changed notifications when backend capabilities change.
- Share backend connections and reconnect them with exponential backoff.
- Support stdio, legacy SSE, and Streamable HTTP backends.
- Optional static Bearer token authentication (`--auth-token` / `MCP_PROXY_AUTH_TOKEN`) with configurable scope (`all`, `mcp`, `sse`).
- Expand environment variables in configuration values.
- Provide health/readiness endpoints and graceful shutdown.
- Run locally or with Docker Compose.

## Quick start

Requirements: Go 1.26.8 or newer.

```sh
cp config.example.json config.json
go run ./cmd/mcp-proxy --config config.json
```

The default endpoints are `http://127.0.0.1:3006/sse` (legacy SSE), `http://127.0.0.1:3006/mcp` (aggregated Streamable HTTP), and `http://127.0.0.1:3006/mcp/<backend>` (per-backend Streamable HTTP).

## Docker Compose

```sh
cp config.example.json config.json
mkdir -p workspace
docker compose -f compose.yml up -d --build
docker compose -f compose.yml logs -f
docker compose -f compose.yml down
```

The default host binding is `127.0.0.1:3006`. Set `MCP_PROXY_BIND=0.0.0.0` in `.env` to expose it on network interfaces, and optionally set `MCP_PROXY_PORT`.

The configuration is mounted read-only at `/etc/mcp-proxy/config.json`. Mount or place file-server data under `./workspace`. Named volumes store the npm cache and Desktop Commander runtime state (configuration, tool history, and logs). These paths remain writable with the read-only container root filesystem. `docker compose down` preserves the volumes; `docker compose down -v` removes them. Desktop Commander records tool arguments and recent result previews, so treat its state volumes as sensitive data.

## Configuration

The configuration retains the common `mcpServers` shape:

```json
{
  "mcpServers": {
    "filesystem": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "/workspace"]
    },
    "remote-sse": {
      "url": "http://127.0.0.1:9000/sse"
    },
    "remote-http": {
      "type": "streamable-http",
      "url": "http://127.0.0.1:9001/mcp",
      "headers": {
        "Authorization": "Bearer ${REMOTE_TOKEN}"
      }
    }
  }
}
```

Backend types are `stdio`, `sse`, and `streamable-http`. If `type` is omitted, a URL ending in an SSE path is treated as SSE; otherwise a URL is treated as Streamable HTTP. Entries without a URL are treated as stdio.

Supported fields: `command`, `args`, `env`, `cwd`, `url`, `headers`, `type`, and optional `name`. Environment variables are expanded in command, arguments, URL, cwd, env values, and header values.

## Endpoints

- `GET /sse` — traditional MCP SSE transport (aggregated).
- `POST <message endpoint>` — created and managed by the official Go MCP SDK for legacy SSE.
- `GET/POST/DELETE /mcp` — aggregated Streamable HTTP transport (path configurable via `--mcp-path`).
- `GET/POST/DELETE /mcp/<backend>` — per-backend Streamable HTTP transport with isolated sessions and unprefixed names/URIs.
- `GET /healthz` — process health.
- `GET /readyz` — backend readiness.

## CLI Flags and Authentication

- `--mcp-path` (default `/mcp`): Streamable HTTP endpoint base path.
- `--sse-path` (default `/sse`): legacy SSE endpoint path.
- `--session-timeout` (default `0`): optional idle timeout for Streamable HTTP sessions (for example `30m`).
- `--auth-token` (or `MCP_PROXY_AUTH_TOKEN`): optional static Bearer token (`Authorization: Bearer <token>`). Prefer setting `MCP_PROXY_AUTH_TOKEN` in the environment rather than passing `--auth-token` on the command line so secrets do not appear in process listings.
- `--auth-scope` (or `MCP_PROXY_AUTH_SCOPE`, default `all`): endpoints protected by Bearer auth (`all`, `mcp`, or `sse`). Health endpoints (`/healthz`, `/readyz`) and CORS `OPTIONS` preflight requests remain unauthenticated.

## Development

```sh
make test
make race
make vet
make build
```

For a local backend with generated PNG/JPEG, text-only, and SVG results, see the [image-output manual test example](examples/image-test-server/README.md).

## Compatibility and scope

The frontend exposes both the official Go MCP SDK's traditional SSE transport and Streamable HTTP transport. Existing sessions receive tool, prompt, and resource list-changed notifications; resource template changes use the resource notification. Backend connections support stdio, SSE, and Streamable HTTP. A disconnected backend's capabilities are removed and restored after reconnect. Failed rediscovery preserves the last successful list for each capability type and retries automatically.

On aggregated endpoints (`/sse` and `/mcp`), tools and prompts use `backend.name` (rewritten with a deterministic SHA-256 suffix up to 128 ASCII characters if invalid or containing `--`), and resources/templates use `mcp-proxy-<hex backend name>:<original URI>`, preserving the original scheme and RFC 6570 expressions (read results also use the proxy URI). On per-backend endpoints (`/mcp/<backend>`), valid tool/prompt names and original resource/template names and URIs are preserved without a backend prefix. Clients should always use the advertised names and URIs.

Integration tests cover ten concurrent SSE clients, independent registries, live capability changes, backend failure/recovery, initialization races, and watcher cleanup. `TestLegacySSEWireCompatibility` independently verifies endpoint events, distinct SDK `sessionid` query parameters, POST messages, MCP initialize, tools/list, tools/call, tools/list_changed, and mixed text/image tool results over HTTP/SSE. The image assertion checks that MIME type, Base64 payload, and content-block order are preserved. See [validation notes](docs/dynamic-capabilities-validation.md). A live MCP-Interceptor Chrome extension session has not been verified in this development environment.

## License

MIT. See [LICENSE](LICENSE).

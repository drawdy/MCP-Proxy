# MCP-Proxy

基于 Go 实现的轻量级 MCP Proxy，同时支持通过 Streamable HTTP（聚合 `/mcp` 与单后端 `/mcp/<backend>`）和传统 SSE（`/sse`）接口暴露多个后端 MCP Server，既可稳定替代 MCP-Interceptor 原先使用的 Node.js Proxy Server，也可直接接入现代 Streamable HTTP 客户端。

[English](README.md)

## 功能

- 聚合多个 MCP 后端的 Tools、Prompts、Resources 和 Resource Templates（`/sse` 与 `/mcp`）。
- 提供按后端拆分的独立 Streamable HTTP 端点（`/mcp/<backend>`），会话完全隔离并保留原始工具、Prompt 与资源名称/URI。
- 在聚合端点上使用 `backend.tool` 命名空间隔离工具。
- 每个前端 SSE 或 Streamable HTTP 客户端拥有独立 MCP Server Session 和能力注册表。
- 后端能力变化时，通过官方 SDK 的 List Changed 通知更新已连接客户端。
- 后端连接共享，断线后指数退避自动重连。
- 支持 stdio、传统 SSE、Streamable HTTP 三种后端。
- 支持可选静态 Bearer Token 鉴权（`--auth-token` / `MCP_PROXY_AUTH_TOKEN`）及作用域控制（`all`、`mcp`、`sse`）。
- 配置支持环境变量展开。
- 提供健康检查、就绪检查和优雅关闭。
- 支持本地运行和 Docker Compose 部署。

## 快速开始

要求 Go 1.26.8 或更高版本。

```sh
cp config.example.json config.json
go run ./cmd/mcp-proxy --config config.json
```

默认入口：`http://127.0.0.1:3006/sse`（传统 SSE）、`http://127.0.0.1:3006/mcp`（聚合 Streamable HTTP）以及 `http://127.0.0.1:3006/mcp/<backend>`（按后端拆分的 Streamable HTTP）。

## Docker Compose 部署

```sh
cp config.example.json config.json
mkdir -p workspace
docker compose -f compose.yml up -d --build
docker compose -f compose.yml logs -f
docker compose -f compose.yml down
```

默认只监听宿主机 `127.0.0.1:3006`。如需局域网访问，在 `.env` 中设置 `MCP_PROXY_BIND=0.0.0.0`，可通过 `MCP_PROXY_PORT` 修改宿主机端口。

配置文件以只读方式挂载到容器内的 `/etc/mcp-proxy/config.json`。文件型 MCP Server 可访问宿主机项目目录下的 `workspace`。npm 缓存以及 Desktop Commander 的配置、工具调用历史和日志分别使用独立 Docker volume，因此在容器根文件系统只读时仍可正常写入。`docker compose down` 会保留这些 volume，`docker compose down -v` 才会删除。Desktop Commander 会记录工具参数和近期结果预览，请将其状态 volume 视为敏感数据。

## 配置

兼容常见的 `mcpServers` 配置结构：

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

后端类型为 `stdio`、`sse`、`streamable-http`。未指定 `type` 时，无 URL 的配置按 stdio 处理；URL 路径包含 SSE 路径时按 SSE 处理，否则按 Streamable HTTP 处理。

支持字段：`command`、`args`、`env`、`cwd`、`url`、`headers`、`type` 和可选的 `name`。环境变量可用于 command、args、url、cwd、env 和 headers 的值。

## 接口

- `GET /sse`：传统 MCP SSE 接口（聚合）。
- `POST <message endpoint>`：由官方 Go MCP SDK 管理（传统 SSE）。
- `GET/POST/DELETE /mcp`：聚合 Streamable HTTP 接口（路径可通过 `--mcp-path` 配置）。
- `GET/POST/DELETE /mcp/<backend>`：单后端 Streamable HTTP 接口，会话隔离并保留原始名称与 URI。
- `GET /healthz`：进程健康检查。
- `GET /readyz`：后端就绪检查。

## 启动参数与鉴权

- `--mcp-path`（默认 `/mcp`）：Streamable HTTP 基础路径。
- `--sse-path`（默认 `/sse`）：传统 SSE 路径。
- `--session-timeout`（默认 `0`）：Streamable HTTP 空闲会话超时时间（例如 `30m`）。
- `--auth-token`（或环境变量 `MCP_PROXY_AUTH_TOKEN`）：可选静态 Bearer Token（`Authorization: Bearer <token>`）。建议通过环境变量 `MCP_PROXY_AUTH_TOKEN` 传入，避免 Token 暴露在命令行参数和进程列表中。
- `--auth-scope`（或环境变量 `MCP_PROXY_AUTH_SCOPE`，默认 `all`）：需要校验 Bearer Token 的接口范围，支持 `all`、`mcp`、`sse`。`/healthz`、`/readyz` 与 CORS `OPTIONS` 预检请求始终免鉴权。

## 本地开发

```sh
make test
make race
make vet
make build
```

本地图片输出联调可使用[图片测试后端示例](examples/image-test-server/README.md)，包含生成的 PNG/JPEG、纯文本和 SVG 返回。

## 当前范围

前端同时提供官方 Go MCP SDK 的传统 SSE 与 Streamable HTTP 实现，支持工具、Prompt、资源列表变更通知；Resource Template 变更使用资源列表通知。后端支持 stdio、SSE 和 Streamable HTTP。断线后撤除对应能力，重连后重新发现并恢复。重新发现某类能力失败时保留该类最近成功的列表，并自动重试。

在聚合端点（`/sse` 与 `/mcp`）上，工具和 Prompt 使用 `backend.name`（需要规范化或截断的工具名追加完整 SHA-256 摘要，长度不超过 128 个 ASCII 字符；包含保留标记 `--` 的名称也会转换，以避免冲突），资源及模板使用 `mcp-proxy-<后端名的十六进制>:<原始 URI>`，保留原 scheme 和 RFC 6570 表达式，读取结果也返回代理 URI。在单后端端点（`/mcp/<backend>`）上，合法的工具/Prompt 名称及资源/模板的名称和 URI 会原样透传而不加后端前缀。客户端应使用列表中实际公布的名称和 URI。

集成测试覆盖十客户端并发、独立注册表、动态能力更新、后端故障恢复、初始化竞态及 watcher 释放。`TestLegacySSEWireCompatibility` 通过原始 HTTP/SSE 验证 endpoint event、SDK 的独立 `sessionid` 查询参数、POST 消息、MCP initialize、tools/list、tools/call、tools/list_changed，以及混合文本/图片的工具结果。图片测试验证 MIME 类型、Base64 数据和 content block 顺序均由代理原样传递。详见[验证记录](docs/dynamic-capabilities-validation.md)。当前开发环境尚未完成真实 MCP-Interceptor Chrome 扩展联调。

## 许可证

MIT，详见 [LICENSE](LICENSE)。

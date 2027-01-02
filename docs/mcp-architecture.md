# MCP architecture

`cmd/mcp` is a protocol adapter, not a second search backend. It speaks the
Model Context Protocol (JSON-RPC 2.0) to a client such as Claude Code, Hermes or
a custom agent, and forwards tool calls to the tavilyd HTTP API with the
operator's key.

## Topology

```mermaid
flowchart LR
    client["Claude Code / Hermes / MCP client"]
    subgraph mcp["tavilyd-mcp (stdio or HTTP)"]
        rpc["JSON-RPC dispatcher"]
        schema["tool schemas"]
        gate["crawl approval gate (HMAC token, audit log)"]
        httpc["HTTP client\n300s timeout"]
    end
    api["tavilyd API\n/search /extract /map /crawl /research"]
    deps["SearXNG · Redis · browser · reranker"]

    client -->|"initialize / tools/list / tools/call"| rpc
    rpc --> schema
    rpc -->|"tavily-crawl only"| gate
    rpc --> httpc
    gate -->|"approved request"| httpc
    httpc -->|"Bearer MCP_API_KEY"| api
    api --> deps
```

## Modes

| mode | transport | use |
|---|---|---|
| stdio (default) | stdin/stdout JSON-RPC | Claude Code, Hermes, local agents |
| HTTP | `POST /mcp`, `GET /health` | remote agents on a private/Tailscale network |

The HTTP mode has **no authentication of its own**. Put it on loopback/Tailscale
or behind an authenticated reverse proxy. The MCP process itself uses
`MCP_API_KEY` when calling the API, so exposing it publicly lets anyone spend
that key.

## Request lifecycle

```mermaid
sequenceDiagram
    participant C as MCP client
    participant M as tavilyd-mcp
    participant A as tavilyd API
    C->>M: initialize
    M-->>C: protocolVersion 2024-11-05, serverInfo
    C->>M: tools/list
    M-->>C: 7 tool definitions (JSON Schema)
    C->>M: tools/call {name, arguments}
    M->>M: map name -> API path, marshal arguments
    M->>A: POST /search (Bearer MCP_API_KEY)
    A-->>M: Tavily-compatible JSON
    alt API 2xx
        M-->>C: content[{type:text,text:<json>}], isError=false
    else API error / >=300
        M-->>C: content[{type:text,text:<error>}], isError=true
    end
```

`initialize`, `ping` and `tools/list` are answered locally; only `tools/call`
touches the network. Notifications (`notifications/*`) are accepted without a
reply.

## Tools

| MCP tool | API endpoint | required |
|---|---|---|
| `tavily-search` | `POST /search` | `query` |
| `tavily-search-images` | `POST /images` | `queries` |
| `tavily-extract` | `POST /extract` | `urls` |
| `tavily-map` | `POST /map` | `url` |
| `tavily-crawl` | `POST /crawl` | `url` |
| `tavily-crawl-confirm` | `POST /crawl` (approved args) | `confirmation_token` |
| `tavily-research` | `POST /research` | `input` |

Tool schemas are deliberately a subset of the full API so a model cannot pass
unknown/huge payloads. The MCP layer does not re-implement auth, quotas, caching
or SSRF protection; those stay in the API.

## Crawl approval gate

`tavily-crawl` is the one tool that can spend an unbounded amount of crawl work
from a single call, so it passes through an approval gate in `approval.go`
before anything is forwarded:

```mermaid
sequenceDiagram
    participant C as MCP client
    participant M as tavilyd-mcp
    participant H as Human
    C->>M: tools/call tavily-crawl {limit: 200}
    M->>M: effective limit 200 > approval limit 25
    M-->>C: approval_required + HMAC token (5 min, single use)
    C->>H: show the requested args
    H-->>C: approve
    C->>M: tools/call tavily-crawl-confirm {confirmation_token}
    M->>M: verify signature, digest, expiry, nonce
    M->>M: POST /crawl with the approved args
    M-->>C: crawl response
```

- The effective limit is the request's `limit` or the API default (50); the
  effective depth is `max_depth` or 1. Approval is required when the limit is
  above `TAVILYD_MCP_CRAWL_APPROVAL_LIMIT` (default 25) or the depth above 2.
  Small crawls bypass the gate and behave exactly as before.
- Tokens are HMAC-SHA256 over a payload binding the tool, the canonical crawl
  arguments, their SHA-256 digest, a random nonce and the expiry. Tampering,
  expiry, replay and argument mismatch are rejected with a stable `reason`.
- The redeemed nonce set lives in memory; the secret comes from
  `TAVILYD_MCP_APPROVAL_SECRET` or a random per-process value.
- `TAVILYD_MCP_AUDIT_LOG` appends `requested` / `approved` / `executed` /
  `rejected` JSONL events. Tokens, secrets and credential-looking arguments are
  never written.

## Configuration

| env | default | effect |
|---|---|---|
| `MCP_API_URL` | `http://127.0.0.1:8080` | API base URL |
| `MCP_API_KEY` | empty | sent as `Authorization: Bearer` |
| `TAVILYD_MCP_CRAWL_APPROVAL_LIMIT` | `25` | page limit above which a crawl needs approval |
| `TAVILYD_MCP_APPROVAL_SECRET` | random per process | HMAC secret for approval tokens, at least 16 bytes |
| `TAVILYD_MCP_AUDIT_LOG` | empty (off) | JSONL audit log path |

```bash
go build -o bin/mcp ./cmd/mcp
MCP_API_URL=https://your-api.example MCP_API_KEY=*** ./bin/mcp
```

## Limits and failure modes

- The MCP server has a **300 s** HTTP timeout; a slow research job returns its
  `request_id` immediately and is polled via `GET /research/{id}`.
- No MCP streaming yet; use the REST/SSE research endpoint for progress.
- MCP framing can succeed while the API returns zero results (upstream engines
  blocked). Check `GET /health` and `/usage`, not just `tools/list`.
- API `401` → bad/missing `MCP_API_KEY`; `429` → per-key rate limit; `432` →
  credit quota.
- A tool error is returned **inside** `result` with `isError: true` (MCP
  convention), not as a JSON-RPC protocol error.

## Source map

| file | role |
|---|---|
| `cmd/mcp/main.go` | stdin loop, HTTP handler, dispatcher, tool schemas, API forwarding |
| `cmd/mcp/approval.go` | crawl approval policy, HMAC tokens, replay store, audit log |
| `docs/mcp.md` | operator/client guide + working demo |
| `internal/api/router.go` | HTTP endpoints the MCP server calls |

# MCP server

`cmd/mcp` exposes tavilyd as a [Model Context Protocol](https://modelcontextprotocol.io)
server. It is a thin JSON-RPC proxy: every tool call is forwarded to the local
HTTP API, so authentication, per-key rate limits, caching, proxying and credits
apply unchanged.

## Why use it

- Any MCP client (Claude Code, Hermes, Cursor, custom agents) gets web search,
  extraction, mapping, crawling and research as tools without writing an API
  client.
- One key and one policy layer: the MCP server does not bypass auth, quotas or
  rate limits.
- Works over **stdio** for local agents and **streamable HTTP** for remote
  agents on a private network.
- The API stays the source of truth; MCP is an adapter, not a second backend.

## Tools

| tool | forwards to | required args |
|---|---|---|
| `tavily-search` | `POST /search` | `query` |
| `tavily-search-images` | `POST /images` | `queries` |
| `tavily-extract` | `POST /extract` | `urls` |
| `tavily-map` | `POST /map` | `url` |
| `tavily-crawl` | `POST /crawl` | `url` |
| `tavily-crawl-confirm` | `POST /crawl` (approved request only) | `confirmation_token` |
| `tavily-research` | `POST /research` | `input` |

Search accepts the usual `search_depth`, `max_results`, `topic`, `time_range`,
`include_domains`, `exclude_domains`, `include_answer`. Image search takes 1-10
`queries`, `max_images` (1-20, default 5), `time_range` and `days`, and returns
one block per query with its own `status` - so a call that loses one query still
brings back the pictures for the others. Extract accepts
`query`, `chunks_per_source`, `extract_depth`, `format`, `include_images`,
`include_favicon`, and - when `format` is `json` - `json_schema` plus an optional
`extract_prompt`; the response carries one object per URL and an
`X-Extract-Mode: llm|deterministic` header. Research returns the API's
`request_id`; poll `GET /research/{id}` for the result.

`tavily-crawl` is gated by a human-approval step for large crawls; see
[Human approval for large crawls](#human-approval-for-large-crawls). Small
crawls behave exactly as before.

## Human approval for large crawls

A crawl is the only MCP tool that can spend an unbounded amount of work from one
call, so `tavily-crawl` never starts a large one on its own. It answers with a
structured `approval_required` document instead, and the request only runs when
a second tool call, `tavily-crawl-confirm`, redeems the token from that document.

### When approval is required

The gate resolves two effective values before anything is sent to the API:

- **effective limit** - the request's `limit`, or the API default (`50`) when the
  tool call omits it.
- **effective depth** - the request's `max_depth`, or the API default (`1`).

Approval is required when `effective limit > TAVILYD_MCP_CRAWL_APPROVAL_LIMIT`
(default `25`) **or** `effective depth > 2`. Everything else executes
immediately. The defaults mirror `internal/api/crawl.go`, so a crawl that omits
`limit` is judged on the 50 pages the API would actually fetch - which needs
approval under the default threshold.

Set the limit to `0` to require approval for every crawl. Invalid numeric
arguments (`limit: "sixty"`, `limit: -1`) are rejected before the gate runs, so a
malformed request can never slip past it.

```json
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"tavily-crawl","arguments":{"url":"https://docs.example.com","limit":200,"max_depth":3}}}
```

```json
{
  "status": "approval_required",
  "reason": "limit 200 exceeds the 25-page approval limit; max_depth 3 exceeds the auto-approved depth 2",
  "tool": "tavily-crawl",
  "args": {"url": "https://docs.example.com", "limit": 200, "max_depth": 3},
  "effective_limit": 200,
  "effective_depth": 3,
  "approval_limit": 25,
  "max_depth_without_approval": 2,
  "estimated_pages": 200,
  "confirmation_token": "tvly-approval.eyJ2IjoxLCJ0b29sIjoidGF2aWx5LWNyYXdsIi...<sig>",
  "token_id": "9f1c2d3e4a5b6c7d",
  "expires_at": "2025-03-04T05:11:07Z",
  "next_step": "Show the requested crawl to a human. Once approved, call tavily-crawl-confirm with this confirmation_token and no other arguments to execute exactly this request."
}
```

`estimated_pages` is the page cap implied by the effective limit: an upper
bound on fetched pages, not a prediction. `approval_required` is **not** an
error (`isError: false`): the call succeeded in producing an approval request.
`args` is exactly what would be executed, so a client or human can show it
before approving.

### Confirming

A human (or an agent relaying to one) approves by calling `tavily-crawl-confirm`
with the token and nothing else:

```json
{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"tavily-crawl-confirm","arguments":{"confirmation_token":"tvly-approval.eyJ2IjoxLCJ..."}}}
```

The confirmed call forwards the approved arguments to `POST /crawl` and returns
the API response in the usual content block. The token itself is never sent to
the API. Repeating the approved arguments alongside the token is allowed as a
cross-check - they must match exactly, otherwise the call is rejected.

### Token rules

- HMAC-SHA256 signed with `TAVILYD_MCP_APPROVAL_SECRET`, or with a random
  per-process secret when that variable is unset.
- The signature covers the tool, the full crawl arguments and their SHA-256
  digest, a random 16-byte nonce, and the expiry, so a token cannot be edited,
  retargeted, or moved to another request.
- Single use: the nonce is consumed before execution. A token whose run fails
  (API error, timeout) stays consumed - request a new approval. Concurrent
  redemptions of one token execute at most once. The redeemed-nonce set is per
  process, so when several MCP replicas share a secret a token is single use per
  replica; keep approvals on one replica (sticky routing) if that matters.
- Expires 5 minutes after issue; `expires_at` is in the response. Expiry is
  checked against the process clock, and a token is rejected at its exact expiry
  instant.
- Unverified tokens are rejected before any payload field is trusted, so a
  rejection never echoes data from a forged token.

Rejections are `isError: true` with a structured document:

```json
{
  "status": "rejected",
  "reason": "token_already_used",
  "message": "approval token was already used; request a new approval with tavily-crawl",
  "tool": "tavily-crawl-confirm",
  "token_id": "9f1c2d3e4a5b6c7d"
}
```

| `reason` | meaning |
|---|---|
| `invalid_token` | empty token, wrong shape, or wrong version prefix |
| `invalid_signature` | payload or signature altered, or minted with a different secret |
| `invalid_payload` | signed payload is unusable (version, tool, or argument digest mismatch) |
| `expired_token` | past `expires_at`; issue a new `tavily-crawl` request |
| `token_already_used` | already redeemed (replay); issue a new `tavily-crawl` request |
| `args_mismatch` | arguments repeated alongside the token differ from the approved ones |

Because the default secret is generated per process, approvals do not survive a
restart: set `TAVILYD_MCP_APPROVAL_SECRET` (at least 16 bytes, e.g.
`make secret`) when the MCP server restarts or runs as several replicas behind a
load balancer. The secret and the token are never logged.

### Audit log

Set `TAVILYD_MCP_AUDIT_LOG=/var/log/tavilyd/mcp-audit.jsonl` to append one JSON
object per approval event. It is off by default; the file is created `0600` on
POSIX systems, and each event is flushed and closed immediately, so log rotation
needs no signal.

```json
{"timestamp":"2025-03-04T05:06:07.123456789Z","event":"requested","tool":"tavily-crawl","outcome":"approval_required","reason":"limit 200 exceeds the 25-page approval limit","token_id":"9f1c2d3e4a5b6c7d","expires_at":"2025-03-04T05:11:07Z","args":{"url":"https://docs.example.com","limit":200,"max_depth":3}}
{"timestamp":"2025-03-04T05:07:02.000000001Z","event":"approved","tool":"tavily-crawl-confirm","outcome":"approved","token_id":"9f1c2d3e4a5b6c7d","expires_at":"2025-03-04T05:11:07Z","args":{"url":"https://docs.example.com","limit":200,"max_depth":3}}
{"timestamp":"2025-03-04T05:07:41.900000000Z","event":"executed","tool":"tavily-crawl-confirm","outcome":"ok","token_id":"9f1c2d3e4a5b6c7d","api_status":200,"args":{"url":"https://docs.example.com","limit":200,"max_depth":3}}
{"timestamp":"2025-03-04T05:08:10.500000000Z","event":"rejected","tool":"tavily-crawl-confirm","outcome":"rejected","reason":"token_already_used","token_id":"9f1c2d3e4a5b6c7d"}
```

| field | meaning |
|---|---|
| `timestamp` | RFC 3339 with nanoseconds, UTC |
| `event` | `requested`, `approved`, `executed`, or `rejected` |
| `tool` | the tool that produced the event |
| `outcome` | `approval_required`, `approved`, `ok`, `api_error`, or `rejected` |
| `reason` | gate reason, rejection reason, `api_status_<code>`, or `api_unreachable` |
| `token_id` | non-secret identifier of the token; absent for unverified tokens |
| `expires_at` | token deadline, when it is known |
| `api_status` | upstream status code for `executed` events |
| `args` | the crawl arguments, with credential-looking fields (`api_key`, `*token*`, `*secret*`, `*password*`, ...) replaced by `[redacted]` |

Small crawls that never enter the approval flow are not audited; they are
ordinary proxied requests. Audit failures are reported on stderr and never fail
a tool call.

## Build and run

```bash
go build -o bin/mcp ./cmd/mcp

# stdio (default), for Claude Code / Hermes / local agents
MCP_API_URL=http://127.0.0.1:8080 \
MCP_API_KEY="$API_KEY" \
./bin/mcp

# streamable HTTP on a private interface
./bin/mcp -http 127.0.0.1:8090
# POST http://127.0.0.1:8090/mcp
# GET  http://127.0.0.1:8090/health
```

| env | default | meaning |
|---|---|---|
| `MCP_API_URL` | `http://127.0.0.1:8080` | tavilyd base URL |
| `MCP_API_KEY` | empty | sent as `Authorization: Bearer` to the API |
| `TAVILYD_MCP_CRAWL_APPROVAL_LIMIT` | `25` | crawl page limit above which a human approval is required; `0` approves nothing automatically |
| `TAVILYD_MCP_APPROVAL_SECRET` | random per process | HMAC secret for approval tokens, at least 16 bytes; set it when the process restarts or runs replicated |
| `TAVILYD_MCP_AUDIT_LOG` | empty (off) | path of the JSONL approval audit log |

Invalid values abort startup instead of falling back to a default, matching the
rest of the server's configuration.

The MCP process itself does **not** authenticate callers. Keep HTTP mode on
loopback/Tailscale, or put an authenticated reverse proxy in front of it. Never
expose `-http 0.0.0.0:8090` to the public internet.

## Client setup

### Claude Code

```bash
claude mcp add tavilyd -- env \
  MCP_API_URL=http://127.0.0.1:8080 \
  MCP_API_KEY="$API_KEY" \
  /absolute/path/to/bin/mcp
```

### Hermes / generic stdio client

```json
{
  "mcpServers": {
    "tavilyd": {
      "command": "/absolute/path/to/bin/mcp",
      "env": {
        "MCP_API_URL": "http://127.0.0.1:8080",
        "MCP_API_KEY": "<API_KEY>"
      }
    }
  }
}
```

### Remote HTTP client

Register `http://<tailscale-host>:8090/mcp` as a streamable HTTP MCP endpoint.
Protect the port with Tailscale/ACL or a reverse proxy.

## Protocol example

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"tavily-search","arguments":{"query":"kubernetes readiness probe","max_results":3}}}
```

`initialize` reports protocol `2024-11-05`; `tools/list` returns the seven tools;
`tools/call` returns MCP content blocks containing the API's JSON response. If
the API returns an error/status >= 300, the tool result has `isError: true` and
the error text in the content block.

## Limits and troubleshooting

- The MCP server has a 300 s HTTP timeout; research jobs still return immediately
  with a `request_id`.
- No streaming over MCP yet; use the REST/SSE `/research/{id}` endpoint for
  progress.
- `401` from the API means `MCP_API_KEY` is missing/invalid. `429` means the key's
  token bucket is exhausted; `432` means the credit quota is exhausted.
- The HTTP MCP handler has no auth of its own; restrict it at the network layer.
- Verify the proxy separately with `initialize` + `tools/list` before debugging
  tool calls. A successful `tools/list` proves the MCP transport, not that the
  upstream API is healthy; check `GET /health` too.

## Verified status

Stdio `initialize`, `tools/list` (7 tools) and a `tools/call tavily-search`
round-trip were exercised against a running tavilyd instance. The MCP transport
returned valid JSON-RPC; an empty result set in that call came from upstream
search results, not from MCP framing. `tools/call tavily-search-images` was also
exercised end to end against a live SearXNG with image engines: one call with two
queries and `max_images: 3` returned six real image URLs (`count: 6`) with source
pages, dimensions and formats, so the forward path is measured, not inferred.
HTTP mode exposes `POST /mcp` and `GET /health`; protect it as described above.

## Demo

![tavilyd MCP working demo](assets/mcp-demo-video.gif)

Actual stdio run: Claude Code calls `tavily-search`, the MCP server forwards it
to the live API, and the response is a normal MCP content block. The capture
contains no API keys or internal endpoints. Static frame: `assets/mcp-demo-video.png`.

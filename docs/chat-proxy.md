# Chat proxy (`cmd/chatproxy`)

`cmd/chatproxy` is a separate, small binary that puts the search API behind an
OpenAI-compatible chat endpoint. Point any OpenAI client at it, name a model,
and the model gets three real tools — **search**, **news** and **crawl** —
answered by the local tavilyd. The upstream model does the thinking; tavilyd does
the retrieval; the client speaks plain OpenAI.

```bash
CHATPROXY_ADDR=:8091 \
UPSTREAM_BASE_URL=http://model-server:8000/v1 \
UPSTREAM_MODEL=Qwen4 \
TAVILYD_URL=http://127.0.0.1:8000 \
TAVILYD_API_KEY=tvly-... \
./chatproxy
```

```bash
curl -s localhost:8091/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"Qwen4","messages":[{"role":"user","content":"What changed in Go 1.27? Cite the source."}]}' \
  | jq -r '.choices[0].message.content'
```

- It is **a separate binary on purpose.** `cmd/server` gains no chat code, no
  new dependency and no new startup risk; a deployment that does not want a chat
  gateway does not build it.
- It uses **only the Go standard library.**
- It never proxies arbitrary tool calls: exactly three local functions are
  injected, everything else the client declared is passed through untouched.

The proxy is a loop driver, not a model. It calls the upstream with the client's
messages plus the tool schemas, executes any `search` / `news` / `crawl` calls
against tavilyd, appends the results, and repeats until the model answers or the
round budget is spent.

## Configuration

Every value is read once at startup; the process fails fast on a bad one and
names the variable to fix.

| Variable | Default | Meaning |
|---|---|---|
| `CHATPROXY_ADDR` | `:8091` | Listen address |
| `UPSTREAM_BASE_URL` | — (**required**) | OpenAI-compatible base URL ending in `/v1`, e.g. `http://127.0.0.1:8000/v1`. Refused if it ends in `/chat/completions`, carries a query string or embeds credentials |
| `UPSTREAM_API_KEY` | empty | Sent as `Authorization: Bearer …` to the model server. Never logged, never returned to a client |
| `UPSTREAM_MODEL` | — (**required**) | Model name sent with every request (for example `Qwen4`) |
| `TAVILYD_URL` | `http://127.0.0.1:8000` | Base URL of the local tavilyd API |
| `TAVILYD_API_KEY` | empty | Bearer token for tavilyd, separate from the upstream credential |
| `CHATPROXY_AUTH_KEYS` | empty | Comma-separated gateway keys. Empty disables gateway auth |
| `CHATPROXY_MAX_ROUNDS` | `4` | Tool rounds before the proxy forces a final answer (`1`–`32`) |
| `CHATPROXY_TIMEOUT` | `120s` | Whole-request budget, every round included |
| `CHATPROXY_TOOL_TIMEOUT` | `60s` | Budget for one tool call; clamped to `CHATPROXY_TIMEOUT` |
| `CHATPROXY_MAX_BODY_BYTES` | `8388608` | Client request body cap (≥ 1024) |
| `CHATPROXY_MAX_UPSTREAM_BYTES` | `33554432` | One upstream response cap (≥ 4096), model and tavilyd alike |
| `CHATPROXY_MAX_TOOL_RESULT_BYTES` | `24576` | How much JSON one tool result may hand to the model |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |

Compose profile `chat` wires these from the host environment; see
[docker-compose.yml](../docker-compose.yml).

## Routes

| Route | What it does |
|---|---|
| `POST /v1/chat/completions` · `POST /chat/completions` | The tool loop, streaming and non-streaming |
| `GET /v1/models` · `GET /models` | The one configured model, so an SDK can discover it |
| `GET /healthz` | Unauthenticated liveness/readiness probe: status, model, tool list, limits. No URL and no key |
| anything else | `404` with the OpenAI error shape; a known path with the wrong method is `405` + `Allow` |

`n`, `temperature`, `max_tokens`, `stop`, `response_format`, `stream_options` and
any other field the proxy does not model are forwarded to the upstream unchanged.
`session_id` is the exception: it is a gateway field and is stripped before the
request leaves the process.

## The tool loop

1. The proxy takes the client's `tools`, appends the three gateway tools and
   sends `tool_choice` as the client gave it **for the first round only**.
2. If the model answers, that answer is returned. Non-streaming responses are
   passed through byte for byte, so unknown upstream fields survive.
3. If the model calls `search` / `news` / `crawl`, the calls run **in parallel**
   against tavilyd, one `role: tool` message per call is appended (ids preserved),
   and the loop continues from step 1.
4. After `CHATPROXY_MAX_ROUNDS` tool rounds, one last call is made with
   `tool_choice: "none"` so the client always receives prose, not a dangling tool
   call. If even that answer contains tool calls, it is returned as-is: the
   gateway does not silently rewrite what the model said.
5. A failing tool (tavilyd down, `429`, timeout, bad arguments) becomes a tool
   result describing the failure. The model decides whether to retry, search
   instead of crawl, or answer without it; the client does not get a `502`
   because a search failed.

### Streaming

`stream: true` returns `text/event-stream`. Text deltas are forwarded the moment
they arrive from the upstream; a gateway tool call is intercepted and never
reaches the client, so the client sees one continuous answer across every round:

```
data: {"id":"chatcmpl-…","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}

data: {"id":"chatcmpl-…","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"Let me "},"finish_reason":null}]}

data: {"id":"chatcmpl-…","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]
```

- The completion `id` is minted once and reused for every chunk, including the
  chunks of later rounds; `model` is the configured model.
- The role delta is sent once, however many rounds ran.
- `finish_reason` is sent once, at the end: `stop` normally, `tool_calls` only
  when the model asked for a **client** tool (see below).
- Token usage is summed across rounds and emitted as one final `usage` chunk when
  the upstream reports it (for example `stream_options.include_usage`). Usage
  from an intermediate tool round is not lost.
- A failure before any chunk is written is a normal JSON error with a status. A
  failure after that is an SSE event `data: {"error":{…}}` followed by
  `data: [DONE]`, so a client is never left waiting.

## Tools

| Tool | Parameters | Backend | Result |
|---|---|---|---|
| `search` | `query` (required), `max_results` (1–20, default 5) | `POST /search` | `{query, max_results, count, total, results:[{title, url, content, score, published_date}]}` |
| `news` | `query` (required), `max_results` (1–20, default 5) | `POST /news`, falling back to `POST /search` with `topic=news` while a deployment has no `/news` route | same shape, plus a `note` explaining the fallback |
| `crawl` | `url` (required) | `POST /crawl` | `{url, content}` — the page as markdown |

- `max_results` is clamped to 1–20 instead of rejected, and a query over 400
  characters is truncated, because tavilyd would reject both and the model reads
  that as "the tool is broken".
- Results are shaped for a model, not for a dashboard: no favicons, no images, no
  credit accounting. `score` is kept so the model can prefer stronger hits.
- A tool result is capped at `CHATPROXY_MAX_TOOL_RESULT_BYTES`. Whole trailing
  results are dropped first, then snippets are shortened, and the payload says
  `"truncated": true`. The model always receives valid JSON.
- Every tool call carries the request's `session_id` in the JSON body **and** in
  an `X-Session-Id` header, together with the tavilyd bearer token. Nothing else
  about the caller is forwarded.

The tool definitions are fixed. `search` and `news` accept exactly `query` and
`max_results`, `crawl` accepts exactly `url`: every extra knob is a chance for a
model to get the call wrong, and the tavilyd defaults are already sensible.

## Client tools

Tools the client declares are preserved, in order, *before* the gateway tools,
and so is `tool_choice`. A tool call for a client-owned name is returned to the
client — that is the only party that can execute it:

- **Only client calls:** the upstream answer is returned unchanged
  (`finish_reason: "tool_calls"`). The proxy never calls a client tool.
- **Gateway and client calls in the same turn:** the gateway calls run, and the
  client receives the assistant message reduced to *its own* calls so the
  conversation stays consistent. The gateway results stay inside that request:
  when the client resumes, the model no longer sees them. Prefer letting the model
  finish with gateway tools before mixing both kinds in one turn.
- **Name collision:** a client tool named `search`, `news` or `crawl` wins. The
  gateway does not inject a duplicate (orphan duplicate names are a protocol
  error for strict servers) and never intercepts that name; `planTools` documents
  this and `TestClientToolNamedSearchIsNotHijacked` pins it.

`tool_choice` is forwarded on the first round only. A caller that forces one
function has asked for that call once; re-sending the instruction after the
gateway executed it would make the model repeat itself until the round cap.

## session_id

| Source | Precedence |
|---|---|
| `session_id` in the JSON body | first |
| `X-Session-Id` request header | second |
| generated | a version 4 UUID |

The effective id is echoed in the `X-Session-Id` response header, on success and
on every failure that got as far as resolving one (upstream error, tool failure,
timeout), so a client can correlate a tool call with the request that caused it.
Values that are not safe identifiers (control characters, spaces, more than 128
bytes, anything outside `A-Za-z0-9-_.:`) are replaced rather than forwarded: the
id travels in an HTTP header, and header injection is not an interesting feature.
tavilyd ignores `session_id` today; the proxy passes it anyway, so the news and
session work can start using it without a client change.

## Authentication

Three credentials, three jobs:

| Credential | Direction | Notes |
|---|---|---|
| `CHATPROXY_AUTH_KEYS` | client → proxy | Optional. `Authorization: Bearer <key>` or `X-Api-Key: <key>`, compared in constant time. Empty means the route is open — never expose it publicly that way |
| `UPSTREAM_API_KEY` | proxy → model server | Server-side only, added by the proxy |
| `TAVILYD_API_KEY` | proxy → tavilyd | Server-side only, added by the proxy |

A client key is never forwarded upstream or to tavilyd, and no credential is
logged or echoed. Anything that could carry one — upstream error bodies, tool
error text, the startup log — passes through a redaction step that replaces
`UPSTREAM_API_KEY` and `TAVILYD_API_KEY` with `[redacted]`.

## Errors

Every failure uses the OpenAI envelope and a status that says what to do:

```json
{"error":{"message":"the upstream model rejected the gateway credentials","type":"upstream_error","param":null,"code":"upstream_auth_failed"}}
```

| Status | `type` | When |
|---|---|---|
| `400` | `invalid_request_error` | Body is not JSON, `messages` is missing/empty, a message has no role, `stream` is not a boolean |
| `401` | `authentication_error` | Gateway key missing or wrong (`WWW-Authenticate: Bearer` is set) |
| `413` | `invalid_request_error` | Body over `CHATPROXY_MAX_BODY_BYTES` (`code: request_too_large`) |
| `415` | `invalid_request_error` | `Content-Type` is neither `application/json` nor `+json` |
| `429` | `rate_limit_error` | The upstream is rate limiting the gateway |
| `4xx` | `upstream_error` | The upstream rejected the request; its reason is passed through, redacted |
| `502` | `upstream_error` | Upstream 401/403 (`upstream_auth_failed`), upstream 5xx (`upstream_unavailable`), an unparseable answer (`invalid_upstream_response`), an oversized answer (`upstream_response_too_large`), or an unreachable model (`upstream_unreachable`) |
| `504` | `timeout_error` | `CHATPROXY_TIMEOUT` elapsed before the model finished |

## Deployment

### Binary

```bash
go build -o bin/chatproxy ./cmd/chatproxy   # or: make chatproxy
bin/chatproxy -healthcheck                  # distroless-style probe, exit 0/1
```

### Container

`Dockerfile.chatproxy` builds a ~15 MB distroless image:

```bash
docker build -f Dockerfile.chatproxy -t tavilyd-chatproxy:local .
docker run --rm -p 8091:8091 --network host \
  -e UPSTREAM_BASE_URL=http://127.0.0.1:8000/v1 -e UPSTREAM_MODEL=Qwen4 \
  -e TAVILYD_URL=http://127.0.0.1:8000 tavilyd-chatproxy:local
```

### Compose profile

The chat proxy is **not** part of the default stack. Opt in:

```bash
UPSTREAM_BASE_URL=http://model:8000/v1 UPSTREAM_MODEL=Qwen4 \
docker compose --profile chat up -d
curl -s localhost:8091/healthz | jq
```

It joins the `backend` network, reaches `api` as `http://api:8080`, and publishes
`CHATPROXY_PUBLISH_PORT` (default `8091`) on the host. It is stateless: none of
the proxy's state survives a restart, and none needs to.

### Sidecars and limits

- One instance handles many concurrent conversations; every request is bounded by
  `CHATPROXY_TIMEOUT`, and streaming responses hold a connection for the whole
  loop. Put it behind the same kind of reverse proxy as any SSE endpoint
  (buffering off; the proxy already sends `X-Accel-Buffering: no`).
- `SIGTERM` drains in-flight requests for up to 20 s before exiting.
- Nothing is cached: two identical questions cost two model calls, on purpose.
  Cache at the client or in front if that matters.

## Limitations (and why)

- **One model.** `UPSTREAM_MODEL` is what every request uses; a client's `model`
  field is replaced. `GET /v1/models` therefore lists exactly one entry. Set the
  variable and restart to change it.
- **`n > 1` is not looped.** Only choice `0` participates in the tool loop; another
  choice's text deltas are forwarded with their own index, and a tool call on
  another choice is treated as client-owned. Ask for one completion at a time.
- **`reasoning_content` is forwarded when the upstream sends it** (vLLM/Qwen
  thinking output) but the loop's own assistant message does not synthesise it.
- **The final answer is not rewritten.** If the model ignores `tool_choice: "none"`
  in the last round, the client sees the tool call it produced — the gateway does
  not invent prose.
- **`/news` fallback stays for older deployments.** The proxy calls `POST /news`
  first; only a deployment that predates the route falls back to `/search` with
  `topic=news`, and the tool result says so.

## Testing

```bash
go test ./cmd/chatproxy -count=1            # 49 test functions (94 cases), no network
go test ./cmd/chatproxy -race -count=1      # includes the streaming tests
```

The suite is `httptest` end to end: a scripted upstream model server, a fake
tavilyd and the real `proxy.handler()` behind `httptest.NewServer`. It covers the
non-streaming and streaming tool loops, `news`/`crawl`, client tools and name
collisions, max rounds, upstream `401`/`429`/`500`, mid-stream failures, gateway
auth, session resolution, the body cap and redaction. Nothing in the suite talks
to the internet.

A real deployment was also exercised against
`http://47.106.12.17:8000/v1` (model `Qwen4`) and a local tavilyd: a
non-streaming request ran `search` → `crawl` → `crawl` and answered with the
cited source; a streaming request returned 263 SSE events, forwarded text at
2.4 s while the loop kept going, and ended with `finish_reason: stop` and
`[DONE]`; forced `news` and `crawl` calls ran once each and then answered; a
client-owned `lookup_order` call came back to the client unexecuted.

## Troubleshooting

| Symptom | Cause |
|---|---|
| `502 upstream_auth_failed` | The model server rejected `UPSTREAM_API_KEY`; the client's key is irrelevant here |
| `504 timeout_error` | `CHATPROXY_TIMEOUT` elapsed; check `tool.call` durations in the log before raising it |
| The model never searches | The upstream must support tool calling (vLLM needs `--enable-auto-tool-choice --tool-call-parser …`). `GET /v1/models` and a plain completion do not prove it does |
| The answer cites nothing | Search returned nothing (`count: 0`); the tool result says so. Check tavilyd `/health` and the SearXNG engine list |
| `401` from the proxy with a working upstream | `CHATPROXY_AUTH_KEYS` is set; send `Authorization: Bearer <gateway key>` |
| `news` results say "endpoint is not available" | Expected until tavilyd ships `POST /news`; the results are real, from `/search` with `topic=news` |

# Screenshots

`POST /screenshot` renders one URL in Chromium and returns a PNG. It is the picture
that `/extract` cannot give you: a page whose layout *is* the answer — a pricing
table rendered client-side, a dashboard, a checkout error state, a chart drawn by a
canvas library.

It is a single-shot renderer, not a browser you drive. One request, one tab, one
navigation, one image; the tab is closed when the capture finishes. If you need to
click through a page, that is the browsing runtime ([docs/browse.md](browse.md)),
which a research job drives.

## Request

```bash
curl -sS -X POST http://localhost:8080/screenshot \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $KEY" \
  -o pricing.png \
  -d '{"url": "https://example.com/pricing", "full_page": true, "width": 1280}'
```

| field | type | default | meaning |
|---|---|---|---|
| `url` | string | required | absolute `http(s)` URL to render |
| `full_page` | bool | `false` | capture the whole document, not just the viewport |
| `width` | int | `1280` | viewport width in CSS pixels, 320–1920 |

`width` is the one layout knob. A 375 render is the phone layout, a 1920 render is
the desktop one, and they are different pictures — which is why the width is part
of the cache key. Height is fixed at 900 for a viewport capture: a page that is
taller than that is what `full_page` is for.

Authentication is the same as `/search`: `Authorization: Bearer <key>`,
`x-api-key: <key>` or a legacy `api_key` field in the body.

## Response

```
HTTP/1.1 200 OK
Content-Type: image/png
Content-Length: 483920
X-Screenshot-URL: https://example.com/pricing
X-Screenshot-Cached: true
```

| header | meaning |
|---|---|
| `Content-Type` | always `image/png` |
| `Content-Length` | byte length of the PNG |
| `X-Screenshot-URL` | the URL as it was rendered (request form, not redirect target) |
| `X-Screenshot-Cached` | `true` when the bytes came from the cache; absent on a fresh render |

A cache hit returns byte-identical bytes, so a client can key its own store on the
image digest. Errors keep the JSON envelope (`{"detail":{"error":"..."}}`) that
every other endpoint uses.

## Caching

Rendered PNGs live in the same two-tier cache as everything else (LRU in front of
Redis) under a key of **url + full_page + width**, for `SCREENSHOT_TTL` (default
`10m`).

- Scheme and host are normalised (they are case-insensitive), the path and query
  are not: `/Pricing` and `/pricing` are different pictures.
- A failed render is never cached. A retry gets a real attempt.
- Concurrent identical requests are de-duplicated by single-flight, so a burst of
  twenty clients asking for one page drives one render and nineteen cache reads.
- `SCREENSHOT_TTL=0` disables caching without disabling the endpoint.

## Errors

| status | when | body |
|---|---|---|
| `400` | `url` missing, not `http(s)`, carries credentials, `width` outside 320–1920, or the URL resolves to an address the SSRF guard refuses (including a redirect hop) | `{"detail":{"error":"..."}}` |
| `401` | missing or invalid key, when authentication is enabled | `{"detail":{"error":"Unauthorized: ..."}}` |
| `422` | body is not the schema at all (e.g. `url` is a number) — the same decode convention as every other endpoint | `{"detail":{"error":"Invalid JSON body: ..."}}` |
| `502` | the browser failed: navigation error, DNS failure, render timeout, or a capture larger than `SCREENSHOT_MAX_BYTES` | `{"detail":{"error":"Screenshot failed: ..."}}` |
| `503` | `SCREENSHOT_ENABLED=off`, or no `BROWSER_URL` configured | `{"detail":{"error":"Screenshot capture is not configured on this server"}}` |

A blocked URL is a `400` rather than a `502` even when the refusal happens on a
redirect hop: the URL was the caller's input, and "your link points at a private
address" is actionable in a way that "the browser failed" is not. The message never
names the internal address.

## Configuration

| variable | default | range | meaning |
|---|---|---|---|
| `SCREENSHOT_ENABLED` | `on` | on/off | mount the endpoint and build the capturer |
| `SCREENSHOT_TTL` | `10m` | 0–24h | cache lifetime of one PNG; `0` disables caching |
| `SCREENSHOT_TIMEOUT` | `20s` | 5s–60s | hard ceiling of one capture, navigation included |
| `SCREENSHOT_MAX_BYTES` | `8M` | 64K–16M | drop a larger capture instead of truncating it |

`BROWSER_URL` is the browser (`ws://`, `wss://`, `http://` or `https://`); the
screenshot capturer and the extraction tier share it, and share the SSRF guard. They
do **not** share a budget: `FETCH_ADVANCED_TIMEOUT` is sized for a DOM dump and is far
too short for a cold full-page render.

Raise `HTTP_WRITE_TIMEOUT` if you raise `SCREENSHOT_TIMEOUT` above it — the server
gives up on the connection at the write timeout, and a 30s capture behind a 20s
write timeout is a client-side error with no useful message. The bundled nginx LB
adds its own `proxy_read_timeout 30s`, so a capture budget above 30s needs both.

## Security

The renderer is a network client that runs someone else's JavaScript, so the rules
are the ones the extractor already uses:

1. **Scheme.** Only `http` and `https`. `file:` would read the container, `data:`
   and `javascript:` would execute something we did not ask for.
2. **SSRF guard.** `security.Guard` validates the URL before the tab exists and
   every document navigation afterwards — including redirects and iframes, because
   the browser resolves DNS itself and a redirect is the cheapest way to reach an
   internal address. `ALLOW_PRIVATE_IPS` and `SSRF_ALLOWLIST` apply unchanged, so one
   allowlist entry covers extraction, crawling and screenshots.
3. **Images are not blocked.** Unlike extraction — which fails image, font and media
   requests to save bytes — a screenshot loads them. A picture of a page with its
   images blocked is a picture of a blank page.
4. **Deadlines.** `SCREENSHOT_TIMEOUT` covers DNS, navigation and capture together,
   and the idle wait is separately bounded, so a page with a heartbeating request
   still produces an image instead of hanging.
5. **Size cap.** A capture over `SCREENSHOT_MAX_BYTES` is dropped with a `502`; a
   truncated PNG is not a valid image and pretending otherwise is worse than failing.

Not done, on purpose: no cookie jar and no session reuse between requests (each
capture gets a fresh tab, so one caller's cookies never leak into another's render),
no form submission, no clicking, no scrolling beyond the full-page capture, no
video, and no PDF output.

## Limitations

- One render at a time per request, and the global rate limit is the only cap on
  concurrent captures. A deployment that expects heavy screenshot traffic should
  size `BROWSER_MAX_TABS` and `RATE_LIMIT_RPS` accordingly.
- Bots and consent walls are not part of the API: the render is what an anonymous
  visitor sees, including the cookie banner.
- `X-Screenshot-URL` reports the requested URL. Following the redirect chain to
  report the final URL would mean widening the `Capturer` interface for a header;
  the final URL is visible in the image itself.

# Emby302Gateway Agent Guide

## Run Command

```bash
go run .
```

- Go standard library only; keep runtime logic in `main.go`.
- No third-party packages or external database.
- Read configuration from process environment variables; never commit secrets.

## Config

- Copy `.env.example` to `.env` and fill in the configuration; `compose.yaml` passes it to the container.
- Required: `EMBY_HOST`, `EMBY_API_KEY`, `OPENLIST_ADDR`, `OPENLIST_TOKEN`.
- Optional: `PORT` (default `18096`).
- `PORT` is validated as an integer from 1 to 65535 at startup.
- `.env` contains secrets and must not be committed. The program does not load `.env` directly.

## Key Files

- `main.go` - single Go entry point and all runtime logic.
- `main_test.go` - standard-library regression tests and benchmarks.
- `compose.yaml`, `.env.example`, `Dockerfile` - container deployment and public environment template.
- `README.md` - user-facing setup and behavior documentation.

## Architecture

- Standard-library `httputil.ReverseProxy` (with pooled 32KiB `bytePool` `BufferPool`) handles all ordinary Emby traffic, including WebSocket upgrades, Range, streaming, request bodies, headers, and upstream redirects.
- Only OpenList HTTP(S) `/d/...` sources matching configured scheme, host, and port are eligible for gateway behavior.
- Local/rclone, unrelated remote sources, live streams, audio, downloads, and transcodes remain Emby requests. `System/Info` is not rewritten.
- `newGateway` precomputes `embyBasePath` and OpenList scheme/host/prefix once at startup.

## Request Flow

- Classify incoming requests once via zero-alloc `classifyRoute`. `routePassthrough` requests go straight to `ReverseProxy.ServeHTTP` without allocating a `requestPlan`, wrapping `context.Context`, or cloning `http.Request`.
- Only `routePlaybackInfo` and `routePlayerScript` attach `*requestPlan` to the request context so `ReverseProxy.Rewrite` (forcing `Accept-Encoding: identity`) and `modifyResponse` skip passthrough traffic in O(1).
- POST PlaybackInfo: read bounded JSON (`<=8MiB`, never preallocating from untrusted client `Content-Length`; response preallocation capped at `64KiB`) to retain body `UserId` in generated stream URLs; forward the original body intact.
- Successful GET/POST PlaybackInfo responses: filter non-target sources via stack-allocated `media` struct first, then decode `map[string]json.RawMessage` only for matching `IsRemote=true`, non-live OpenList video sources while preserving large integers (`json.RawMessage`) and leaving other sources untouched. Filter audio-only sources via `MediaStreams` because PlaybackInfo JSON lacks the `.strm` library path.
- Generate API-relative `DirectStreamUrl` without an `/emby` prefix (Emby clients prepend their API base path), with `MediaSourceId`, `Static=true`, and `PlaySessionId`. Preserve caller authentication and header `UserId`/`DeviceId` in player URLs, including a caller header token or existing upstream stream URL token; never fall back to the configured API key.
- Successful GET `basehtmlplayer.js` responses: extend the original CORS expression only for sources marked `XOpenListDirectStream`.
- GET `/videos/{id}/stream[.extension]?Static=true` and `/videos/{id}/original[.extension]`: attempt OpenList resolution. Support optional `/emby` prefix and case-insensitive API routes.
- Extract caller credentials once via `extractCaller`: unified precedence `query(api_key / X-Emby-Token) > header(X-Emby-Token) > Authorization / X-Emby-Authorization`, recognizing case-insensitive Emby query names and `X-Emby-Device-Id` without case-variant duplicates.
- All other requests, including video HEAD and WebSocket upgrades, use `ReverseProxy` unchanged.

## Resolution

- Use client query/header credentials for Emby API requests. The configured `EMBY_API_KEY` identifies a trusted integration request only; it is never substituted for caller credentials.
- `fetchEmbyJSON` strips conditional request headers (`If-None-Match`, `If-Modified-Since`, `If-Match`, `If-Unmodified-Since`) alongside `Range`/`If-Range`, and both `fetchEmbyJSON` and `resolveOpenList` drain small response bodies (`<=64KiB`) before closing for HTTP/1.1 keep-alive reuse.
- For user requests, identify `UserId` from query/auth headers or a matching `/Sessions` device session, then authorize `/Users/{id}` (`EnableMediaPlayback`) before querying `/Items`. Never query `/Items` before caller identity is confirmed.
- Query the requested item and source; require item `Path` ending in `.strm`, non-Audio `MediaType`, a remote non-live source, and a matching OpenList URL. Missing requested `MediaSourceId` must not fall back to the first source.
- Send OpenList `/api/fs/get` the decoded path, configured `OPENLIST_TOKEN`, and client `User-Agent`.
- Resolve a fresh HTTP(S) `raw_url` through OpenList for each eligible request (no direct-link cache; signed URLs may be short-lived and bound to client UA/IP).
- Bound the complete resolution attempt to 15 seconds. Any lookup/parse/OpenList failure returns a `decision` and proxies the original request; video streaming has no short overall timeout.

## Logging

All output goes to stdout/stderr. Ordinary pass-through requests (including expected non-OpenList video, audio, local, and live items) are not logged. Use `[server]`, `[playback]`, `[video]`, and `[openlist]` via `(decision).log` for targeted decisions, including structured `[video] fallback stage=... reason=...` and `reason=timeout`/`reason=canceled` diagnostics. Never log transport errors raw in `ErrorHandler`, unconfirmed item IDs (`!d.itemOK`), credentials, file paths, or signed CDN URLs.

## Development Notes

- Keep a single runtime file and standard-library-only implementation.
- Default to zero inline comments in `main.go`; record non-obvious invariants in `AGENTS.md`.
- Run `gofmt -w main.go main_test.go`, `go test -race ./...`, `go vet ./...`, and `go build .` (locally or in `golang:1.27.3` via Docker).
- Route changes require matching `README.md` and guide updates. Verify targeted 302 and unchanged Emby behavior, including WebSocket, authentication, request/response preservation, and failure fallback.

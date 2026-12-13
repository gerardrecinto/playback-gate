# playback-gate

**Live site: https://gerardrecinto.github.io/playback-gate/**

A Go service that decides who may play what on a subscription video platform. It answers entitlement checks, issues short-lived signed playback tokens, and ingests playback events through a bounded queue. Built for read-heavy, high-traffic use: cached reads with stampede protection, backpressure instead of latency growth, Prometheus metrics, graceful shutdown.

## Run it

Needs Go 1.21 or newer (it fetches the Go version in `go.mod` itself) and `curl`. No database to install.

```
git clone https://github.com/gerardrecinto/playback-gate && cd playback-gate
bash quickstart.sh
```

`quickstart.sh` starts the server, registers a title and a subscriber, shows a denied check, upgrades the plan, gets a token, verifies it, sends an event, prints metrics, and stops the server. Its real output is in [docs/quickstart-output.txt](docs/quickstart-output.txt).

To run the server on its own:

```
export SIGNING_KEY=$(openssl rand -hex 32) ADMIN_KEY=$(openssl rand -hex 16)
go run ./cmd/playback-gate -addr :8080
```

## API

| Method and path | What it does |
|---|---|
| `GET /v1/entitlements/{user}/{title}` | `{"allowed":true,"reason":"ok"}` or a reason: `no_subscription`, `expired`, `plan_too_low`, `title_not_found` |
| `POST /v1/playback-tokens` | Checks entitlement, returns a 5 minute signed token. `403` when denied, `429` over the per-user rate limit |
| `GET /v1/playback-tokens/verify?token=` | What an edge or CDN calls to check a token |
| `POST /v1/events` | Accepts a playback event (`202`). `429` with `Retry-After` when the queue is full |
| `PUT /v1/admin/titles`, `PUT /v1/admin/subscriptions` | Admin writes, need the `X-Admin-Key` header |
| `/healthz`, `/readyz`, `/metrics` | Liveness, readiness (pings the database), Prometheus |

## How it holds up

- **Reads:** TTL cache plus singleflight. 100 concurrent misses for one user make one database call (tested).
- **Writes:** events go into a bounded queue; one flusher batches them into single transactions, retries with jittered backoff, then dead-letters. Full queue means `429`, not a slow API.
- **Errors:** a database failure during a check returns `503`, never a guessed allow or deny.
- **Security:** HMAC-SHA256 tokens with key ids for rotation, constant-time comparison, admin key check, 1 MiB body cap, unknown JSON fields rejected, server timeouts set.
- **Shutdown:** SIGTERM stops new requests, finishes in-flight ones, drains the queue.

Every choice and what it costs is in [docs/design.md](docs/design.md), including the known limits: a hard crash loses unflushed events, and with several instances a revoked subscription can keep working for up to the cache TTL on instances that did not get the write.

## Benchmarks

Measured on an Apple M4 with the server and load generator on the same machine, so read them as relative numbers, not capacity. Full output in [docs/bench-load.txt](docs/bench-load.txt) and [docs/bench-token.txt](docs/bench-token.txt).

- Mixed load (90% entitlement reads, 10% event writes, 64 workers): 71k to 79k requests per second, p99 3.2 to 3.8 ms, 0 errors across three 8 second runs. Every accepted event was flushed; no dead letters.
- Token signing about 0.8 microseconds, verification about 1.0 microsecond (`go test -bench . ./internal/token`).

Reproduce:

```
go build -o out/playback-gate ./cmd/playback-gate && go build -o out/loadgen ./cmd/loadgen
export SIGNING_KEY=$(openssl rand -hex 32) ADMIN_KEY=$(openssl rand -hex 16)
out/playback-gate -addr :8080 &
out/loadgen -url http://localhost:8080 -c 64 -d 8s -write-pct 10
```

## Tests

`go test -race ./...` covers token signing and rotation, entitlement decisions and the stampede case, queue batching, retry, dead-lettering and drain, and the HTTP API end to end. CI runs it with `quickstart.sh` on GitHub Actions and GitLab CI (the GitLab file has not run on a live GitLab runner). A Dockerfile builds a distroless image; I built it and checked `/healthz` in the container.

MIT licensed.

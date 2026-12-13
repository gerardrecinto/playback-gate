# Design notes and trade-offs

Each choice names what it costs and when to switch. These are design choices for this repo, not claims about a production system.

## SQLite behind a Store interface
- **Chose** SQLite (pure Go driver, WAL mode). **Instead of** Postgres.
- **Why:** one command to run, no containers, real SQL and transactions for the demo and tests.
- **Costs:** one writer at a time, one node. Pragmas go in the DSN because they are per connection; setting them once on the pool left other connections without a busy timeout.
- **Switch when** more than one instance must share state. The `Store` interface is the seam; `InsertEvents` is already idempotent (`INSERT OR IGNORE` on the event id).

## In-process queue for playback events
- **Chose** a bounded channel with a batching flusher, retries with jittered backoff, and a dead-letter table. **Instead of** Kafka or SQS.
- **Why:** the API stays fast (a write is a channel send), the database sees few large transactions, and overload becomes a clear `429` with `Retry-After` instead of latency growth.
- **Costs:** events accepted but not yet flushed are lost if the process is killed hard. Graceful shutdown drains the queue; a crash does not. Delivery is at least once with idempotent writes, not exactly once.
- **Switch when** events cannot be lost. Replace `Enqueue` with a producer to a durable log and keep the flusher as the consumer. The handler code does not change.

## Entitlement cache with singleflight
- **Chose** a 30 second TTL cache per instance, explicit invalidation on admin writes, and singleflight on misses. **Instead of** a shared cache.
- **Why:** reads dominate. A popular title expiring from cache would otherwise send every concurrent request to the database; singleflight collapses them to one call (tested: 100 goroutines, 1 read).
- **Costs:** with more than one instance, an admin write invalidates only the instance that received it. Other instances serve the old answer for up to the TTL. A revoked subscription can keep playing new sessions for up to 30 seconds on those instances.
- **Switch when** that window is too long. Publish invalidations on a channel (Redis pub/sub, NATS) or drop the TTL.

## HMAC tokens with key ids
- **Chose** `v1.<kid>.<claims>.<hmac>`, SHA-256, constant-time compare, 5 minute TTL. **Instead of** JWT with asymmetric keys.
- **Why:** the edge and this service share a secret in the demo, verification is about 1 microsecond, and a `kid` allows rotation: set `PREVIOUS_SIGNING_KEY` and old tokens keep verifying until they expire.
- **Costs:** anything that can verify can also mint. **Switch when** untrusted parties (partners, CDNs you do not run) verify tokens: use Ed25519 and publish the public key.

## Failure behavior
- A database error during an entitlement check returns `503`, never allow and never deny, so clients retry instead of caching a wrong answer.
- Per-user token rate limit (token bucket) returns `429` with `Retry-After`. Idle limiters are removed by a background sweep so the map cannot grow forever.
- Request bodies are capped at 1 MiB, unknown JSON fields are rejected, and every request has a 3 second context deadline. Server read, write and idle timeouts are set.
- On SIGTERM the server stops accepting requests, finishes in-flight ones, then drains the event queue before exit.

## Observability
`/metrics` exposes request latency histograms by route and status, token outcomes, cache hits and misses, queue depth, flushed events, retries and dead letters. Logs are JSON through `log/slog`.

#!/usr/bin/env bash
# Starts the server, walks the API once with curl, shows metrics, and stops it.
set -euo pipefail
cd "$(dirname "$0")"
export SIGNING_KEY="${SIGNING_KEY:-$(openssl rand -hex 32)}" ADMIN_KEY="${ADMIN_KEY:-$(openssl rand -hex 16)}"
db=$(mktemp -d)/demo.db
CGO_ENABLED=0 go build -o "$(dirname "$db")/pg" ./cmd/playback-gate
"$(dirname "$db")/pg" -addr :18090 -db "$db" >/dev/null 2>&1 &
pid=$!; trap 'kill -TERM $pid 2>/dev/null; wait $pid 2>/dev/null || true' EXIT
for _ in $(seq 50); do curl -sf localhost:18090/healthz >/dev/null && break; sleep 0.1; done
A=(-H "X-Admin-Key: $ADMIN_KEY" -H 'Content-Type: application/json')
exp=$(date -u -v+30d +%FT%TZ 2>/dev/null || date -u -d '+30 days' +%FT%TZ)
say() { printf '\n$ %s\n' "$*"; }
say "register a premium title and a standard subscriber"
curl -s -o /dev/null -w '%{http_code}\n' -X PUT "${A[@]}" localhost:18090/v1/admin/titles -d '{"id":"film-1","tier":"premium"}'
curl -s -o /dev/null -w '%{http_code}\n' -X PUT "${A[@]}" localhost:18090/v1/admin/subscriptions -d "{\"user_id\":\"alice\",\"plan\":\"standard\",\"expires_at\":\"$exp\"}"
say "can alice play film-1? (standard plan, premium title)"
curl -s localhost:18090/v1/entitlements/alice/film-1
say "upgrade alice, then ask for a playback token"
curl -s -o /dev/null -w '%{http_code}\n' -X PUT "${A[@]}" localhost:18090/v1/admin/subscriptions -d "{\"user_id\":\"alice\",\"plan\":\"premium\",\"expires_at\":\"$exp\"}"
tok=$(curl -s -X POST localhost:18090/v1/playback-tokens -d '{"user_id":"alice","title_id":"film-1"}' | sed 's/.*"token":"\([^"]*\)".*/\1/')
echo "token: ${tok:0:48}..."
say "verify the token (what a CDN edge would call)"
curl -s "localhost:18090/v1/playback-tokens/verify?token=$tok"
say "send a playback event, then read metrics"
curl -s -o /dev/null -w '%{http_code}\n' -X POST localhost:18090/v1/events -d '{"id":"e1","user_id":"alice","title_id":"film-1","kind":"start"}'
sleep 0.3
curl -s localhost:18090/metrics | grep -E '^(playback_tokens_total|events_flushed_total|events_ingest_total|entitlement_cache_lookups_total)'

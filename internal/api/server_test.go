package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gerardrecinto/playback-gate/internal/entitle"
	"github.com/gerardrecinto/playback-gate/internal/ingest"
	"github.com/gerardrecinto/playback-gate/internal/metrics"
	"github.com/gerardrecinto/playback-gate/internal/store"
	"github.com/gerardrecinto/playback-gate/internal/token"
)

type env struct {
	ts *httptest.Server
	db *store.SQLite
	q  *ingest.Queue
}

func setup(t *testing.T, qcfg ingest.Config, rps float64, burst int) *env {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var q *ingest.Queue
	m := metrics.New(func() float64 { return float64(q.Len()) })
	q = ingest.New(db, qcfg, m, log)
	go q.Run()
	signer, _ := token.New("k1", map[string][]byte{"k1": []byte("0123456789abcdef0123456789abcdef")}, nil)
	srv := New(Deps{Store: db, Entitle: entitle.New(db, time.Second, m, nil), Queue: q, Signer: signer,
		Metrics: m, Log: log, AdminKey: "admin-secret", TokenRPS: rps, TokenBurst: burst})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); _ = q.Close(context.Background()); db.Close() })
	return &env{ts, db, q}
}

func (e *env) do(t *testing.T, method, path, body string, hdr ...string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, e.ts.URL+path, strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (e *env) seed(t *testing.T) {
	t.Helper()
	a := []string{"X-Admin-Key", "admin-secret"}
	if c, b := e.do(t, "PUT", "/v1/admin/titles", `{"id":"film-1","tier":"standard"}`, a...); c != 204 {
		t.Fatal(c, b)
	}
	exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if c, b := e.do(t, "PUT", "/v1/admin/subscriptions", `{"user_id":"u1","plan":"premium","expires_at":"`+exp+`"}`, a...); c != 204 {
		t.Fatal(c, b)
	}
}

func TestAdminRequiresKey(t *testing.T) {
	e := setup(t, ingest.Config{}, 0, 0)
	if c, _ := e.do(t, "PUT", "/v1/admin/titles", `{"id":"a","tier":"basic"}`); c != 401 {
		t.Fatalf("want 401, got %d", c)
	}
	if c, _ := e.do(t, "PUT", "/v1/admin/titles", `{"id":"a","tier":"basic"}`, "X-Admin-Key", "wrong"); c != 401 {
		t.Fatalf("want 401, got %d", c)
	}
}

func TestEntitlementAndTokenFlow(t *testing.T) {
	e := setup(t, ingest.Config{}, 0, 0)
	e.seed(t)
	c, body := e.do(t, "GET", "/v1/entitlements/u1/film-1", "")
	if c != 200 || !strings.Contains(body, `"allowed":true`) {
		t.Fatal(c, body)
	}
	c, body = e.do(t, "POST", "/v1/playback-tokens", `{"user_id":"u1","title_id":"film-1"}`)
	if c != 200 {
		t.Fatal(c, body)
	}
	var out struct{ Token string }
	_ = json.Unmarshal([]byte(body), &out)
	c, body = e.do(t, "GET", "/v1/playback-tokens/verify?token="+out.Token, "")
	if c != 200 || !strings.Contains(body, `"u":"u1"`) {
		t.Fatal(c, body)
	}
	if c, _ = e.do(t, "GET", "/v1/playback-tokens/verify?token="+out.Token+"x", ""); c != 401 {
		t.Fatalf("tampered token must be 401, got %d", c)
	}
}

func TestDeniedUserGetsNoToken(t *testing.T) {
	e := setup(t, ingest.Config{}, 0, 0)
	e.seed(t)
	c, body := e.do(t, "POST", "/v1/playback-tokens", `{"user_id":"stranger","title_id":"film-1"}`)
	if c != 403 || !strings.Contains(body, entitle.NoSub) {
		t.Fatal(c, body)
	}
}

func TestTokenRateLimitPerUser(t *testing.T) {
	e := setup(t, ingest.Config{}, 1, 2)
	e.seed(t)
	req := `{"user_id":"u1","title_id":"film-1"}`
	codes := []int{}
	for i := 0; i < 4; i++ {
		c, _ := e.do(t, "POST", "/v1/playback-tokens", req)
		codes = append(codes, c)
	}
	if codes[0] != 200 || codes[1] != 200 || codes[3] != 429 {
		t.Fatalf("codes %v", codes)
	}
	if c, _ := e.do(t, "POST", "/v1/playback-tokens", `{"user_id":"someone-else","title_id":"film-1"}`); c == 429 {
		t.Fatal("another user must not be limited")
	}
}

func TestRejectsBadBodies(t *testing.T) {
	e := setup(t, ingest.Config{}, 0, 0)
	for _, b := range []string{``, `{`, `{"user_id":"u1","title_id":"t","extra":1}`, `{"user_id":"u1","title_id":"t"} {}`} {
		if c, _ := e.do(t, "POST", "/v1/playback-tokens", b); c != 400 {
			t.Errorf("body %q: want 400, got %d", b, c)
		}
	}
}

func TestEventsAreAcceptedAndPersisted(t *testing.T) {
	e := setup(t, ingest.Config{FlushEvery: 10 * time.Millisecond}, 0, 0)
	if c, b := e.do(t, "POST", "/v1/events", `{"id":"e1","user_id":"u1","title_id":"film-1","kind":"start"}`); c != 202 {
		t.Fatal(c, b)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n, _ := e.db.CountEvents(context.Background()); n == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("event never reached the database")
}

func TestFullQueueReturns429WithRetryAfter(t *testing.T) {
	db, _ := store.Open(filepath.Join(t.TempDir(), "t.db"))
	defer db.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	q := ingest.New(db, ingest.Config{Size: 1}, nil, log) // flusher never started
	m := metrics.New(func() float64 { return 0 })
	signer, _ := token.New("k", map[string][]byte{"k": []byte("0123456789abcdef0123456789abcdef")}, nil)
	ts := httptest.NewServer(New(Deps{Store: db, Entitle: entitle.New(db, time.Second, m, nil), Queue: q, Signer: signer, Metrics: m, Log: log}).Handler())
	defer ts.Close()
	post := func() *http.Response {
		r, err := http.Post(ts.URL+"/v1/events", "application/json", strings.NewReader(`{"id":"`+time.Now().String()+`","user_id":"u","title_id":"t","kind":"k"}`))
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r
	}
	post()
	r := post()
	if r.StatusCode != 429 || r.Header.Get("Retry-After") == "" {
		t.Fatalf("got %d %q", r.StatusCode, r.Header.Get("Retry-After"))
	}
}

func TestHealthReadyMetrics(t *testing.T) {
	e := setup(t, ingest.Config{}, 0, 0)
	for _, p := range []string{"/healthz", "/readyz"} {
		if c, _ := e.do(t, "GET", p, ""); c != 200 {
			t.Errorf("%s: %d", p, c)
		}
	}
	e.seed(t)
	e.do(t, "GET", "/v1/entitlements/u1/film-1", "")
	c, body := e.do(t, "GET", "/metrics", "")
	if c != 200 || !strings.Contains(body, "http_request_duration_seconds_bucket") || !strings.Contains(body, "events_queue_depth") {
		t.Fatal("metrics missing expected series")
	}
}

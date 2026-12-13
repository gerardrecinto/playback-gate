// Package api is the HTTP layer: routing, auth, limits, logging and metrics.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/time/rate"

	"github.com/gerardrecinto/playback-gate/internal/entitle"
	"github.com/gerardrecinto/playback-gate/internal/ingest"
	"github.com/gerardrecinto/playback-gate/internal/metrics"
	"github.com/gerardrecinto/playback-gate/internal/store"
	"github.com/gerardrecinto/playback-gate/internal/token"
)

type Deps struct {
	Store    store.Store
	Entitle  *entitle.Service
	Queue    *ingest.Queue
	Signer   *token.Signer
	Metrics  *metrics.M
	Log      *slog.Logger
	AdminKey string
	TokenTTL time.Duration
	// Per-user limit for token requests.
	TokenRPS   float64
	TokenBurst int
}

type Server struct {
	d        Deps
	mu       sync.Mutex
	limiters map[string]*limiter
	mux      *http.ServeMux
}

type limiter struct {
	l    *rate.Limiter
	seen time.Time
}

func New(d Deps) *Server {
	if d.TokenTTL == 0 {
		d.TokenTTL = 5 * time.Minute
	}
	if d.TokenRPS == 0 {
		d.TokenRPS, d.TokenBurst = 5, 10
	}
	s := &Server{d: d, limiters: map[string]*limiter{}, mux: http.NewServeMux()}
	s.route("GET /v1/entitlements/{user}/{title}", s.getEntitlement)
	s.route("POST /v1/playback-tokens", s.issueToken)
	s.route("GET /v1/playback-tokens/verify", s.verifyToken)
	s.route("POST /v1/events", s.postEvent)
	s.route("PUT /v1/admin/subscriptions", s.admin(s.putSubscription))
	s.route("PUT /v1/admin/titles", s.admin(s.putTitle))
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	s.mux.HandleFunc("GET /readyz", s.ready)
	s.mux.Handle("GET /metrics", promhttp.HandlerFor(d.Metrics.Reg, promhttp.HandlerOpts{}))
	return s
}

func (s *Server) Handler() http.Handler { return s.recoverer(s.mux) }

// GC removes idle rate limiters so the map cannot grow without bound.
func (s *Server) GC(ctx context.Context, every, idle time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.mu.Lock()
			for k, v := range s.limiters {
				if now.Sub(v.seen) > idle {
					delete(s.limiters, k)
				}
			}
			s.mu.Unlock()
		}
	}
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) { w.code = c; w.ResponseWriter.WriteHeader(c) }

// route wraps a handler with timing, metrics and a per-request timeout.
func (s *Server) route(pattern string, h http.HandlerFunc) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		sw := &statusWriter{ResponseWriter: w, code: 200}
		h(sw, r.WithContext(ctx))
		s.d.Metrics.HTTPDuration.WithLabelValues(pattern, strconv.Itoa(sw.code)).Observe(time.Since(start).Seconds())
	})
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				s.d.Log.Error("panic", "path", r.URL.Path, "panic", p)
				writeErr(w, http.StatusInternalServerError, "internal")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Admin-Key")
		if s.d.AdminKey == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.d.AdminKey)) != 1 {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request body")
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "bad request body")
		return false
	}
	return true
}

func (s *Server) allow(user string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.limiters[user]
	if !ok {
		l = &limiter{l: rate.NewLimiter(rate.Limit(s.d.TokenRPS), s.d.TokenBurst)}
		s.limiters[user] = l
	}
	l.seen = time.Now()
	return l.l.Allow()
}

func (s *Server) getEntitlement(w http.ResponseWriter, r *http.Request) {
	dec, err := s.d.Entitle.Check(r.Context(), r.PathValue("user"), r.PathValue("title"))
	if err != nil {
		s.d.Log.Error("entitlement check", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "try again")
		return
	}
	writeJSON(w, http.StatusOK, dec)
}

type tokenReq struct {
	UserID  string `json:"user_id"`
	TitleID string `json:"title_id"`
}

func (s *Server) issueToken(w http.ResponseWriter, r *http.Request) {
	var req tokenReq
	if !decode(w, r, &req) {
		return
	}
	if req.UserID == "" || req.TitleID == "" {
		writeErr(w, http.StatusBadRequest, "user_id and title_id are required")
		return
	}
	if !s.allow(req.UserID) {
		s.d.Metrics.TokensIssued.WithLabelValues("rate_limited").Inc()
		w.Header().Set("Retry-After", "1")
		writeErr(w, http.StatusTooManyRequests, "slow down")
		return
	}
	dec, err := s.d.Entitle.Check(r.Context(), req.UserID, req.TitleID)
	if err != nil {
		s.d.Log.Error("entitlement check", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "try again")
		return
	}
	if !dec.Allowed {
		s.d.Metrics.TokensIssued.WithLabelValues("denied").Inc()
		writeJSON(w, http.StatusForbidden, dec)
		return
	}
	tok, c := s.d.Signer.Sign(req.UserID, req.TitleID, s.d.TokenTTL)
	s.d.Metrics.TokensIssued.WithLabelValues("issued").Inc()
	writeJSON(w, http.StatusOK, map[string]any{"token": tok, "expires_at": c.Exp})
}

func (s *Server) verifyToken(w http.ResponseWriter, r *http.Request) {
	c, err := s.d.Signer.Verify(r.URL.Query().Get("token"))
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) postEvent(w http.ResponseWriter, r *http.Request) {
	var e store.Event
	if !decode(w, r, &e) {
		return
	}
	if e.ID == "" || e.UserID == "" || e.Title == "" || e.Kind == "" {
		writeErr(w, http.StatusBadRequest, "id, user_id, title_id and kind are required")
		return
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	switch err := s.d.Queue.Enqueue(e); {
	case errors.Is(err, ingest.ErrFull):
		w.Header().Set("Retry-After", "1")
		writeErr(w, http.StatusTooManyRequests, "queue full")
	case err != nil:
		writeErr(w, http.StatusServiceUnavailable, "shutting down")
	default:
		w.WriteHeader(http.StatusAccepted)
	}
}

func (s *Server) putSubscription(w http.ResponseWriter, r *http.Request) {
	var x store.Subscription
	if !decode(w, r, &x) {
		return
	}
	if x.UserID == "" || x.Plan == "" || x.ExpiresAt.IsZero() {
		writeErr(w, http.StatusBadRequest, "user_id, plan and expires_at are required")
		return
	}
	if err := s.d.Store.UpsertSubscription(r.Context(), x); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "try again")
		return
	}
	s.d.Entitle.InvalidateUser(x.UserID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) putTitle(w http.ResponseWriter, r *http.Request) {
	var t store.Title
	if !decode(w, r, &t) {
		return
	}
	if t.ID == "" || t.Tier == "" {
		writeErr(w, http.StatusBadRequest, "id and tier are required")
		return
	}
	if err := s.d.Store.UpsertTitle(r.Context(), t); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "try again")
		return
	}
	s.d.Entitle.InvalidateTitle(t.ID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := s.d.Store.Ping(ctx); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "database unreachable")
		return
	}
	w.WriteHeader(http.StatusOK)
}

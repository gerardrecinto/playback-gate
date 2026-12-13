// Package entitle decides whether a user may play a title.
//
// Reads go through a small TTL cache. Concurrent misses for the same key share
// one database call (singleflight), so a popular title does not stampede the
// database when its cache entry expires.
package entitle

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/gerardrecinto/playback-gate/internal/metrics"
	"github.com/gerardrecinto/playback-gate/internal/store"
)

const (
	OK            = "ok"
	NoSub         = "no_subscription"
	Expired       = "expired"
	PlanTooLow    = "plan_too_low"
	TitleNotFound = "title_not_found"
)

var planRank = map[string]int{"basic": 1, "standard": 2, "premium": 3}
var tierRank = map[string]int{"basic": 1, "standard": 2, "premium": 3}

type Decision struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason"`
}

type entry[T any] struct {
	v     T
	found bool
	until time.Time
}

type cache[T any] struct {
	mu  sync.RWMutex
	m   map[string]entry[T]
	ttl time.Duration
	now func() time.Time
}

func newCache[T any](ttl time.Duration, now func() time.Time) *cache[T] {
	return &cache[T]{m: map[string]entry[T]{}, ttl: ttl, now: now}
}

func (c *cache[T]) get(k string) (entry[T], bool) {
	c.mu.RLock()
	e, ok := c.m[k]
	c.mu.RUnlock()
	return e, ok && c.now().Before(e.until)
}

func (c *cache[T]) put(k string, v T, found bool) {
	c.mu.Lock()
	if len(c.m) > 100_000 { // cheap bound: drop everything rather than grow without limit
		c.m = map[string]entry[T]{}
	}
	c.m[k] = entry[T]{v: v, found: found, until: c.now().Add(c.ttl)}
	c.mu.Unlock()
}

func (c *cache[T]) del(k string) { c.mu.Lock(); delete(c.m, k); c.mu.Unlock() }

type Service struct {
	db   store.Store
	subs *cache[store.Subscription]
	tts  *cache[store.Title]
	sf   singleflight.Group
	m    *metrics.M
	now  func() time.Time
}

func New(db store.Store, ttl time.Duration, m *metrics.M, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{db: db, subs: newCache[store.Subscription](ttl, now), tts: newCache[store.Title](ttl, now), m: m, now: now}
}

func (s *Service) lookup(result string) {
	if s.m != nil {
		s.m.CacheLookups.WithLabelValues(result).Inc()
	}
}

func (s *Service) sub(ctx context.Context, user string) (store.Subscription, bool, error) {
	if e, ok := s.subs.get(user); ok {
		s.lookup("hit")
		return e.v, e.found, nil
	}
	s.lookup("miss")
	r, err, _ := s.sf.Do("s:"+user, func() (any, error) {
		v, found, err := s.db.Subscription(ctx, user)
		if err == nil {
			s.subs.put(user, v, found)
		}
		return entry[store.Subscription]{v: v, found: found}, err
	})
	if err != nil {
		return store.Subscription{}, false, err
	}
	e := r.(entry[store.Subscription])
	return e.v, e.found, nil
}

func (s *Service) title(ctx context.Context, id string) (store.Title, bool, error) {
	if e, ok := s.tts.get(id); ok {
		s.lookup("hit")
		return e.v, e.found, nil
	}
	s.lookup("miss")
	r, err, _ := s.sf.Do("t:"+id, func() (any, error) {
		v, found, err := s.db.Title(ctx, id)
		if err == nil {
			s.tts.put(id, v, found)
		}
		return entry[store.Title]{v: v, found: found}, err
	})
	if err != nil {
		return store.Title{}, false, err
	}
	e := r.(entry[store.Title])
	return e.v, e.found, nil
}

// Check returns a decision. Database errors are returned, never turned into a deny
// or an allow, so callers can answer 503 instead of guessing.
func (s *Service) Check(ctx context.Context, user, titleID string) (Decision, error) {
	t, ok, err := s.title(ctx, titleID)
	if err != nil {
		return Decision{}, err
	}
	if !ok {
		return Decision{false, TitleNotFound}, nil
	}
	sub, ok, err := s.sub(ctx, user)
	if err != nil {
		return Decision{}, err
	}
	switch {
	case !ok:
		return Decision{false, NoSub}, nil
	case !sub.ExpiresAt.After(s.now()):
		return Decision{false, Expired}, nil
	case planRank[sub.Plan] < tierRank[t.Tier]:
		return Decision{false, PlanTooLow}, nil
	}
	return Decision{true, OK}, nil
}

// Invalidate drops cached entries after a write so changes show up immediately.
func (s *Service) InvalidateUser(user string) { s.subs.del(user) }
func (s *Service) InvalidateTitle(id string)  { s.tts.del(id) }

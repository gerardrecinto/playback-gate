package entitle

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gerardrecinto/playback-gate/internal/store"
)

type slowStore struct {
	store.Store
	calls atomic.Int32
}

func (s *slowStore) Subscription(ctx context.Context, u string) (store.Subscription, bool, error) {
	s.calls.Add(1)
	time.Sleep(50 * time.Millisecond)
	return s.Store.Subscription(ctx, u)
}

func setup(t *testing.T) (*slowStore, *time.Time, *Service) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Unix(1_700_000_000, 0).UTC()
	ss := &slowStore{Store: db}
	return ss, &now, New(ss, 30*time.Second, nil, func() time.Time { return now })
}

func TestDecisions(t *testing.T) {
	ss, now, svc := setup(t)
	ctx := context.Background()
	_ = ss.UpsertTitle(ctx, store.Title{ID: "movie-p", Tier: "premium"})
	_ = ss.UpsertTitle(ctx, store.Title{ID: "movie-b", Tier: "basic"})
	_ = ss.UpsertSubscription(ctx, store.Subscription{UserID: "basic-user", Plan: "basic", ExpiresAt: now.Add(time.Hour)})
	_ = ss.UpsertSubscription(ctx, store.Subscription{UserID: "premium-user", Plan: "premium", ExpiresAt: now.Add(time.Hour)})
	_ = ss.UpsertSubscription(ctx, store.Subscription{UserID: "old-user", Plan: "premium", ExpiresAt: now.Add(-time.Hour)})
	cases := []struct {
		user, title, reason string
		allowed             bool
	}{
		{"premium-user", "movie-p", OK, true},
		{"basic-user", "movie-b", OK, true},
		{"basic-user", "movie-p", PlanTooLow, false},
		{"old-user", "movie-b", Expired, false},
		{"nobody", "movie-b", NoSub, false},
		{"premium-user", "missing", TitleNotFound, false},
	}
	for _, c := range cases {
		d, err := svc.Check(ctx, c.user, c.title)
		if err != nil || d.Allowed != c.allowed || d.Reason != c.reason {
			t.Errorf("%s/%s: got %+v %v, want %v %s", c.user, c.title, d, err, c.allowed, c.reason)
		}
	}
}

func TestStampedeCollapsesToOneDatabaseCall(t *testing.T) {
	ss, now, svc := setup(t)
	ctx := context.Background()
	_ = ss.UpsertTitle(ctx, store.Title{ID: "t", Tier: "basic"})
	_ = ss.UpsertSubscription(ctx, store.Subscription{UserID: "u", Plan: "basic", ExpiresAt: now.Add(time.Hour)})
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = svc.Check(ctx, "u", "t") }()
	}
	wg.Wait()
	if n := ss.calls.Load(); n != 1 {
		t.Fatalf("want 1 subscription read, got %d", n)
	}
}

func TestInvalidateShowsChangeImmediately(t *testing.T) {
	ss, now, svc := setup(t)
	ctx := context.Background()
	_ = ss.UpsertTitle(ctx, store.Title{ID: "t", Tier: "basic"})
	d, _ := svc.Check(ctx, "u", "t")
	if d.Reason != NoSub {
		t.Fatalf("got %+v", d)
	}
	_ = ss.UpsertSubscription(ctx, store.Subscription{UserID: "u", Plan: "basic", ExpiresAt: now.Add(time.Hour)})
	svc.InvalidateUser("u")
	if d, _ := svc.Check(ctx, "u", "t"); !d.Allowed {
		t.Fatalf("got %+v", d)
	}
}

func TestCacheExpires(t *testing.T) {
	ss, now, svc := setup(t)
	ctx := context.Background()
	_ = ss.UpsertTitle(ctx, store.Title{ID: "t", Tier: "basic"})
	_, _ = svc.Check(ctx, "u", "t")
	*now = now.Add(31 * time.Second)
	_, _ = svc.Check(ctx, "u", "t")
	if n := ss.calls.Load(); n != 2 {
		t.Fatalf("want 2 reads after expiry, got %d", n)
	}
}

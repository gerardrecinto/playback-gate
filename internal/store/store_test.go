package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T) *SQLite {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestSubscriptionRoundTripAndUpdate(t *testing.T) {
	s, ctx := open(t), context.Background()
	if _, ok, _ := s.Subscription(ctx, "u1"); ok {
		t.Fatal("should not exist")
	}
	exp := time.Unix(2_000_000_000, 0).UTC()
	_ = s.UpsertSubscription(ctx, Subscription{"u1", "basic", exp})
	_ = s.UpsertSubscription(ctx, Subscription{"u1", "premium", exp})
	got, ok, err := s.Subscription(ctx, "u1")
	if err != nil || !ok || got.Plan != "premium" || !got.ExpiresAt.Equal(exp) {
		t.Fatalf("got %+v %v %v", got, ok, err)
	}
}

func TestInsertEventsIsIdempotent(t *testing.T) {
	s, ctx := open(t), context.Background()
	evs := []Event{{"e1", "u", "t", "start", time.Now()}, {"e2", "u", "t", "stop", time.Now()}}
	for i := 0; i < 3; i++ {
		if err := s.InsertEvents(ctx, evs); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := s.CountEvents(ctx); n != 2 {
		t.Fatalf("want 2 rows, got %d", n)
	}
}

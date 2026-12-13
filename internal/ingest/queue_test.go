package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gerardrecinto/playback-gate/internal/store"
)

type fakeStore struct {
	store.Store
	failFirst atomic.Int32 // remaining InsertEvents calls that fail
	always    bool
	inserted  atomic.Int32
	dead      atomic.Int32
	attempts  atomic.Int32
}

func (f *fakeStore) InsertEvents(_ context.Context, evs []store.Event) error {
	f.attempts.Add(1)
	if f.always || f.failFirst.Add(-1) >= 0 {
		return errors.New("db down")
	}
	f.inserted.Add(int32(len(evs)))
	return nil
}

func (f *fakeStore) InsertDeadLetter(context.Context, store.Event, string) error {
	f.dead.Add(1)
	return nil
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func ev(i int) store.Event {
	return store.Event{ID: fmt.Sprint(i), UserID: "u", Title: "t", Kind: "start", At: time.Now()}
}

func TestBatchesAndDrainsOnClose(t *testing.T) {
	f := &fakeStore{}
	q := New(f, Config{Size: 1000, BatchSize: 50, FlushEvery: time.Hour}, nil, quiet())
	go q.Run()
	for i := 0; i < 120; i++ {
		if err := q.Enqueue(ev(i)); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := q.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.inserted.Load(); n != 120 {
		t.Fatalf("want 120 written, got %d", n)
	}
	if err := q.Enqueue(ev(999)); !errors.Is(err, ErrClosed) {
		t.Fatalf("want ErrClosed, got %v", err)
	}
}

func TestFlushOnTimer(t *testing.T) {
	f := &fakeStore{}
	q := New(f, Config{Size: 100, BatchSize: 100, FlushEvery: 20 * time.Millisecond}, nil, quiet())
	go q.Run()
	_ = q.Enqueue(ev(1))
	deadline := time.Now().Add(time.Second)
	for f.inserted.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.inserted.Load() != 1 {
		t.Fatal("timer flush did not happen")
	}
	_ = q.Close(context.Background())
}

func TestBackpressureWhenFull(t *testing.T) {
	q := New(&fakeStore{}, Config{Size: 2}, nil, quiet()) // flusher not started on purpose
	_ = q.Enqueue(ev(1))
	_ = q.Enqueue(ev(2))
	if err := q.Enqueue(ev(3)); !errors.Is(err, ErrFull) {
		t.Fatalf("want ErrFull, got %v", err)
	}
}

func TestRetriesThenSucceeds(t *testing.T) {
	f := &fakeStore{}
	f.failFirst.Store(2)
	q := New(f, Config{BatchSize: 1, MaxTries: 4, BaseDelay: time.Millisecond}, nil, quiet())
	go q.Run()
	_ = q.Enqueue(ev(1))
	_ = q.Close(context.Background())
	if f.inserted.Load() != 1 || f.attempts.Load() != 3 || f.dead.Load() != 0 {
		t.Fatalf("inserted=%d attempts=%d dead=%d", f.inserted.Load(), f.attempts.Load(), f.dead.Load())
	}
}

func TestDeadLettersAfterMaxTries(t *testing.T) {
	f := &fakeStore{always: true}
	q := New(f, Config{BatchSize: 2, MaxTries: 3, BaseDelay: time.Millisecond}, nil, quiet())
	go q.Run()
	_ = q.Enqueue(ev(1))
	_ = q.Enqueue(ev(2))
	_ = q.Close(context.Background())
	if f.attempts.Load() != 3 || f.dead.Load() != 2 {
		t.Fatalf("attempts=%d dead=%d", f.attempts.Load(), f.dead.Load())
	}
}

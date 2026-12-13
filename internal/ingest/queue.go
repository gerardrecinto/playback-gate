// Package ingest accepts playback events fast and writes them in batches.
//
// Enqueue never blocks: a full queue returns ErrFull so the API can answer 429
// and the client backs off. A single flusher batches events, retries failed
// batches with exponential backoff and jitter, and moves events that still
// fail to a dead-letter table. Close drains what is already queued.
package ingest

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/gerardrecinto/playback-gate/internal/metrics"
	"github.com/gerardrecinto/playback-gate/internal/store"
)

var (
	ErrFull   = errors.New("ingest: queue full")
	ErrClosed = errors.New("ingest: closed")
)

type Config struct {
	Size       int           // queue capacity
	BatchSize  int           // flush when this many events are waiting
	FlushEvery time.Duration // or when this much time passed
	MaxTries   int
	BaseDelay  time.Duration
}

func (c *Config) defaults() {
	if c.Size == 0 {
		c.Size = 10_000
	}
	if c.BatchSize == 0 {
		c.BatchSize = 200
	}
	if c.FlushEvery == 0 {
		c.FlushEvery = 100 * time.Millisecond
	}
	if c.MaxTries == 0 {
		c.MaxTries = 4
	}
	if c.BaseDelay == 0 {
		c.BaseDelay = 50 * time.Millisecond
	}
}

type Queue struct {
	cfg  Config
	db   store.Store
	m    *metrics.M
	log  *slog.Logger
	ch   chan store.Event
	mu   sync.RWMutex
	shut bool
	done chan struct{}
}

func New(db store.Store, cfg Config, m *metrics.M, log *slog.Logger) *Queue {
	cfg.defaults()
	return &Queue{cfg: cfg, db: db, m: m, log: log, ch: make(chan store.Event, cfg.Size), done: make(chan struct{})}
}

func (q *Queue) Len() int { return len(q.ch) }

func (q *Queue) count(outcome string) {
	if q.m != nil {
		q.m.EventsIn.WithLabelValues(outcome).Inc()
	}
}

func (q *Queue) Enqueue(e store.Event) error {
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.shut {
		return ErrClosed
	}
	select {
	case q.ch <- e:
		q.count("accepted")
		return nil
	default:
		q.count("rejected_full")
		return ErrFull
	}
}

// Run starts the flusher. It returns after Close has been called and the queue is drained.
func (q *Queue) Run() {
	defer close(q.done)
	batch := make([]store.Event, 0, q.cfg.BatchSize)
	tick := time.NewTicker(q.cfg.FlushEvery)
	defer tick.Stop()
	flush := func() {
		if len(batch) > 0 {
			q.write(batch)
			batch = batch[:0]
		}
	}
	for {
		select {
		case e, ok := <-q.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, e)
			if len(batch) >= q.cfg.BatchSize {
				flush()
			}
		case <-tick.C:
			flush()
		}
	}
}

func (q *Queue) write(batch []store.Event) {
	var err error
	for try := 0; try < q.cfg.MaxTries; try++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = q.db.InsertEvents(ctx, batch)
		cancel()
		if err == nil {
			if q.m != nil {
				q.m.EventsFlushed.Add(float64(len(batch)))
			}
			return
		}
		if q.m != nil {
			q.m.FlushRetries.Inc()
		}
		d := q.cfg.BaseDelay << try
		time.Sleep(d/2 + rand.N(d/2+1)) // jitter so retries from many replicas do not line up
	}
	q.log.Error("batch failed, dead-lettering", "events", len(batch), "err", err)
	for _, e := range batch {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if derr := q.db.InsertDeadLetter(ctx, e, err.Error()); derr != nil {
			q.log.Error("dead letter failed, event lost", "id", e.ID, "err", derr)
		} else if q.m != nil {
			q.m.DeadLetters.Inc()
		}
		cancel()
	}
}

// Close stops accepting events, flushes what is queued and waits for the flusher.
func (q *Queue) Close(ctx context.Context) error {
	q.mu.Lock()
	if !q.shut {
		q.shut = true
		close(q.ch)
	}
	q.mu.Unlock()
	select {
	case <-q.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

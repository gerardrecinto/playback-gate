// playback-gate: entitlement checks and signed playback tokens for a
// subscription video service.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gerardrecinto/playback-gate/internal/api"
	"github.com/gerardrecinto/playback-gate/internal/entitle"
	"github.com/gerardrecinto/playback-gate/internal/ingest"
	"github.com/gerardrecinto/playback-gate/internal/metrics"
	"github.com/gerardrecinto/playback-gate/internal/store"
	"github.com/gerardrecinto/playback-gate/internal/token"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	dsn := flag.String("db", "playback-gate.db", "SQLite file")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	signKey := os.Getenv("SIGNING_KEY")
	admin := os.Getenv("ADMIN_KEY")
	if len(signKey) < 32 || admin == "" {
		log.Error("set SIGNING_KEY (32+ characters) and ADMIN_KEY, for example: SIGNING_KEY=$(openssl rand -hex 32) ADMIN_KEY=$(openssl rand -hex 16) playback-gate")
		os.Exit(2)
	}
	keys := map[string][]byte{"k1": []byte(signKey)}
	if old := os.Getenv("PREVIOUS_SIGNING_KEY"); old != "" {
		keys["k0"] = []byte(old) // still accepted for verification during rotation
	}
	signer, err := token.New("k1", keys, nil)
	if err != nil {
		log.Error("signer", "err", err)
		os.Exit(1)
	}
	db, err := store.Open(*dsn)
	if err != nil {
		log.Error("open database", "err", err)
		os.Exit(1)
	}
	defer db.Close()

	var q *ingest.Queue
	m := metrics.New(func() float64 { return float64(q.Len()) })
	q = ingest.New(db, ingest.Config{}, m, log)
	go q.Run()

	srv := api.New(api.Deps{Store: db, Entitle: entitle.New(db, 30*time.Second, m, nil), Queue: q,
		Signer: signer, Metrics: m, Log: log, AdminKey: admin})
	gcCtx, stopGC := context.WithCancel(context.Background())
	go srv.GC(gcCtx, time.Minute, 10*time.Minute)

	hs := &http.Server{Addr: *addr, Handler: srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		log.Info("listening", "addr", *addr)
		if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Error("serve", "err", err)
			stop()
		}
	}()
	<-ctx.Done()
	log.Info("shutting down")
	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = hs.Shutdown(shutdown) // stop taking requests, finish the ones in flight
	stopGC()
	if err := q.Close(shutdown); err != nil { // then drain queued events to the database
		log.Error("drain", "err", err)
	}
	log.Info("bye")
}

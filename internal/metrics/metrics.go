// Package metrics holds the Prometheus collectors used across the service.
package metrics

import "github.com/prometheus/client_golang/prometheus"

type M struct {
	Reg           *prometheus.Registry
	HTTPDuration  *prometheus.HistogramVec
	TokensIssued  *prometheus.CounterVec
	CacheLookups  *prometheus.CounterVec
	EventsIn      *prometheus.CounterVec
	EventsFlushed prometheus.Counter
	FlushRetries  prometheus.Counter
	DeadLetters   prometheus.Counter
	QueueDepth    prometheus.GaugeFunc
	depth         func() float64
}

// New registers all collectors. depth reports the current queue length.
func New(depth func() float64) *M {
	m := &M{Reg: prometheus.NewRegistry(), depth: depth}
	m.HTTPDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "http_request_duration_seconds", Help: "Request latency by route and status.",
		Buckets: []float64{.0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1},
	}, []string{"route", "status"})
	m.TokensIssued = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "playback_tokens_total", Help: "Playback token requests by outcome."}, []string{"outcome"})
	m.CacheLookups = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "entitlement_cache_lookups_total", Help: "Entitlement cache lookups by result."}, []string{"result"})
	m.EventsIn = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "events_ingest_total", Help: "Playback events by outcome (accepted, rejected_full)."}, []string{"outcome"})
	m.EventsFlushed = prometheus.NewCounter(prometheus.CounterOpts{Name: "events_flushed_total", Help: "Events written to the database."})
	m.FlushRetries = prometheus.NewCounter(prometheus.CounterOpts{Name: "events_flush_retries_total", Help: "Batch write retries."})
	m.DeadLetters = prometheus.NewCounter(prometheus.CounterOpts{Name: "events_dead_letters_total", Help: "Events moved to the dead-letter table."})
	m.QueueDepth = prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "events_queue_depth", Help: "Events waiting to be written."}, depth)
	m.Reg.MustRegister(m.HTTPDuration, m.TokensIssued, m.CacheLookups, m.EventsIn, m.EventsFlushed, m.FlushRetries, m.DeadLetters, m.QueueDepth)
	return m
}

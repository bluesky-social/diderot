package retrieve

import (
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics is the Prometheus sink for hybrid retrieval and the FTS backfill
// worker. A nil Metrics pointer is safe and records nothing.
type Metrics struct {
	requests        *prometheus.CounterVec
	stageDuration   *prometheus.HistogramVec
	lexicalOutcomes *prometheus.CounterVec
	candidates      *prometheus.CounterVec

	ftsPending       prometheus.Gauge
	ftsPopulated     prometheus.Counter
	ftsBatches       *prometheus.CounterVec
	ftsBatchDuration prometheus.Histogram
}

// NewMetrics registers the retrieve and FTS backfill collectors on reg.
// Duplicate registrations reuse the existing collector so tests and multi-term
// restarts stay idempotent. A nil reg returns a no-op sink.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	if reg == nil {
		return &Metrics{}
	}
	return &Metrics{
		requests: regCounterVec(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "diderot_retrieve_requests_total",
			Help: "Count of hybrid retrieval calls by outcome (ok, error).",
		}, []string{"outcome"})),
		stageDuration: regHistogramVec(reg, prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "diderot_retrieve_duration_seconds",
			Help:    "Hybrid retrieval stage latency in seconds (total, embed, dense, lexical, dereference).",
			Buckets: prometheus.ExponentialBuckets(0.002, 2, 13),
		}, []string{"stage"})),
		lexicalOutcomes: regCounterVec(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "diderot_retrieve_lexical_outcomes_total",
			Help: "Count of Postgres FTS lexical leg outcomes (ok, timeout, error, skipped).",
		}, []string{"outcome"})),
		candidates: regCounterVec(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "diderot_retrieve_candidates_total",
			Help: "Total retrieval candidates produced by leg (dense, lexical, fused).",
		}, []string{"leg"})),
		ftsPending: regGauge(reg, prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "diderot_fts_backfill_queue_pending",
			Help: "Number of event_chunks rows still awaiting search_tsv backfill.",
		})),
		ftsPopulated: regCounter(reg, prometheus.NewCounter(prometheus.CounterOpts{
			Name: "diderot_fts_backfill_chunks_populated_total",
			Help: "Total event_chunks rows populated by the FTS backfill worker.",
		})),
		ftsBatches: regCounterVec(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "diderot_fts_backfill_batches_total",
			Help: "Count of FTS backfill batches by outcome (ok, error).",
		}, []string{"outcome"})),
		ftsBatchDuration: regHistogram(reg, prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "diderot_fts_backfill_batch_duration_seconds",
			Help:    "Duration of one FTS backfill batch transaction in seconds.",
			Buckets: prometheus.ExponentialBuckets(0.005, 2, 12),
		})),
	}
}

func (m *Metrics) observeRetrieve(
	outcome string,
	totalDur, embedDur, denseDur, lexDur, derefDur time.Duration,
	lexOutcome string,
	denseCount, lexCount, fusedCount int,
) {
	if m == nil {
		return
	}
	if m.requests != nil {
		m.requests.WithLabelValues(outcome).Inc()
	}
	if m.stageDuration != nil {
		m.stageDuration.WithLabelValues("total").Observe(totalDur.Seconds())
		if embedDur > 0 {
			m.stageDuration.WithLabelValues("embed").Observe(embedDur.Seconds())
		}
		if denseDur > 0 {
			m.stageDuration.WithLabelValues("dense").Observe(denseDur.Seconds())
		}
		if lexDur > 0 {
			m.stageDuration.WithLabelValues("lexical").Observe(lexDur.Seconds())
		}
		if derefDur > 0 {
			m.stageDuration.WithLabelValues("dereference").Observe(derefDur.Seconds())
		}
	}
	if m.lexicalOutcomes != nil && lexOutcome != "" {
		m.lexicalOutcomes.WithLabelValues(lexOutcome).Inc()
	}
	if m.candidates != nil {
		if denseCount > 0 {
			m.candidates.WithLabelValues("dense").Add(float64(denseCount))
		}
		if lexCount > 0 {
			m.candidates.WithLabelValues("lexical").Add(float64(lexCount))
		}
		if fusedCount > 0 {
			m.candidates.WithLabelValues("fused").Add(float64(fusedCount))
		}
	}
}

func (m *Metrics) setFTSPending(n int64) {
	if m == nil || m.ftsPending == nil {
		return
	}
	m.ftsPending.Set(float64(n))
}

func (m *Metrics) observeFTSBatch(outcome string, chunks int64, dur time.Duration) {
	if m == nil {
		return
	}
	if m.ftsBatches != nil {
		m.ftsBatches.WithLabelValues(outcome).Inc()
	}
	if m.ftsBatchDuration != nil {
		m.ftsBatchDuration.Observe(dur.Seconds())
	}
	if m.ftsPopulated != nil && chunks > 0 {
		m.ftsPopulated.Add(float64(chunks))
	}
}

func regCounterVec(reg prometheus.Registerer, c *prometheus.CounterVec) *prometheus.CounterVec {
	if err := reg.Register(c); err != nil {
		var are prometheus.AlreadyRegisteredError
		if errors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(*prometheus.CounterVec); ok {
				return existing
			}
		}
	}
	return c
}

func regHistogramVec(reg prometheus.Registerer, h *prometheus.HistogramVec) *prometheus.HistogramVec {
	if err := reg.Register(h); err != nil {
		var are prometheus.AlreadyRegisteredError
		if errors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(*prometheus.HistogramVec); ok {
				return existing
			}
		}
	}
	return h
}

func regCounter(reg prometheus.Registerer, c prometheus.Counter) prometheus.Counter {
	if err := reg.Register(c); err != nil {
		var are prometheus.AlreadyRegisteredError
		if errors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(prometheus.Counter); ok {
				return existing
			}
		}
	}
	return c
}

func regGauge(reg prometheus.Registerer, g prometheus.Gauge) prometheus.Gauge {
	if err := reg.Register(g); err != nil {
		var are prometheus.AlreadyRegisteredError
		if errors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(prometheus.Gauge); ok {
				return existing
			}
		}
	}
	return g
}

func regHistogram(reg prometheus.Registerer, h prometheus.Histogram) prometheus.Histogram {
	if err := reg.Register(h); err != nil {
		var are prometheus.AlreadyRegisteredError
		if errors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(prometheus.Histogram); ok {
				return existing
			}
		}
	}
	return h
}

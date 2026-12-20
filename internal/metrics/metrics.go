// Package metrics is what integration tells Prometheus beyond the RPC and job metrics of gocommon: the state of the connections per
// provider (read from the database on a scrape and kept for a short time) and what the syncs did. Names are integration_<thing>_<unit>;
// the rules and dashboard of mm-monitoring depend on them. The label `provider` is the id of a provider: a handful.
package metrics

import (
	"context"
	"sync"
	"time"

	"github.com/huponx/integration/internal/store"
	"github.com/prometheus/client_golang/prometheus"
)

// Source is what the collector reads the state from.
type Source interface {
	Gauges(ctx context.Context) (*store.Gauges, error)
}

// Syncs counts the syncs of a dataset by provider and what came of them. A nil *Syncs counts nothing.
type Syncs struct {
	total   *prometheus.CounterVec
	seconds *prometheus.HistogramVec
	records prometheus.Counter
}

// NewSyncs makes the counters and registers them.
func NewSyncs(reg prometheus.Registerer) *Syncs {
	s := &Syncs{
		total: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "integration_syncs_total",
			Help: "Syncs of a dataset of a connection, by provider and result: ok, or the reason it failed (auth_failed, unavailable, ...)."}, []string{"provider", "result"}),
		seconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "integration_sync_duration_seconds",
			Help: "How long a dataset takes to fetch from the provider.", Buckets: prometheus.ExponentialBuckets(0.1, 3, 8)}, []string{"provider"}),
		records: prometheus.NewCounter(prometheus.CounterOpts{Name: "integration_records_changed_total", Help: "Records that were new or changed in a sync."}),
	}
	reg.MustRegister(s.total, s.seconds, s.records)
	return s
}

// Observe counts one sync: result is "ok" or the reason of a failure, changed the records that were new or changed (d is not used: see Took).
func (s *Syncs) Observe(providerID, result string, _ time.Duration, changed int) {
	if s == nil {
		return
	}
	if providerID == "" {
		providerID = "unknown"
	}
	s.total.WithLabelValues(providerID, result).Inc()
	if changed > 0 {
		s.records.Add(float64(changed))
	}
}

// Took records how long the provider took to answer a fetch (the fetch, not the storing).
func (s *Syncs) Took(providerID string, d time.Duration) {
	if s == nil || d <= 0 {
		return
	}
	if providerID == "" {
		providerID = "unknown"
	}
	s.seconds.WithLabelValues(providerID).Observe(d.Seconds())
}

// Collector reads the state of the connections on a scrape (kept for ttl).
type Collector struct {
	src Source
	ttl time.Duration

	mu    sync.Mutex
	at    time.Time
	gauge *store.Gauges
	up    bool

	conns, failing, lag, oldest, dep *prometheus.Desc
}

// NewCollector makes the collector.
func NewCollector(src Source, ttl time.Duration) *Collector {
	d := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(name, help, labels, nil)
	}
	return &Collector{
		src: src, ttl: ttl,
		conns:   d("integration_connections", "Connections by provider and status (active, paused, error, action_required).", "provider", "status"),
		failing: d("integration_connections_failing", "Active connections whose last syncs failed, by provider.", "provider"),
		lag:     d("integration_sync_lag_seconds", "How long the most overdue due sync of an active connection has waited past its time, by provider (0: none).", "provider"),
		oldest:  d("integration_oldest_ok_age_seconds", "How long ago the least recently synced active connection last ended well, by provider.", "provider"),
		dep:     d("integration_dependency_up", "1 when the dependency answers.", "dependency"),
	}
}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.conns, c.failing, c.lag, c.oldest, c.dep} {
		ch <- d
	}
}

func (c *Collector) read() (*store.Gauges, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < c.ttl {
		return c.gauge, c.up
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	g, err := c.src.Gauges(ctx)
	c.at, c.up = time.Now(), err == nil
	if err == nil {
		c.gauge = g
	}
	return c.gauge, c.up
}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	g, up := c.read()
	v := 0.0
	if up {
		v = 1
	}
	ch <- prometheus.MustNewConstMetric(c.dep, prometheus.GaugeValue, v, "postgres")
	if g == nil {
		return
	}
	for p, st := range g.Providers {
		for status, n := range st.ByStatus {
			ch <- prometheus.MustNewConstMetric(c.conns, prometheus.GaugeValue, float64(n), p, status)
		}
		ch <- prometheus.MustNewConstMetric(c.failing, prometheus.GaugeValue, float64(st.Failing), p)
		ch <- prometheus.MustNewConstMetric(c.lag, prometheus.GaugeValue, st.SyncLagSeconds, p)
		ch <- prometheus.MustNewConstMetric(c.oldest, prometheus.GaugeValue, st.OldestOKSeconds, p)
	}
}

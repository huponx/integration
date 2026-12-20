package metrics

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/huponx/integration/internal/store"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type fake struct {
	g     *store.Gauges
	err   error
	reads int
}

func (f *fake) Gauges(context.Context) (*store.Gauges, error) { f.reads++; return f.g, f.err }

func TestCollectorShowsTheConnectionsPerProvider(t *testing.T) {
	f := &fake{g: &store.Gauges{Providers: map[string]*store.ConnStat{
		"evn": {ByStatus: map[string]int64{"active": 3, "error": 1}, Failing: 2, SyncLagSeconds: 4000, OldestOKSeconds: 90000},
	}}}
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(NewCollector(f, time.Hour))
	want := `
# HELP integration_connections Connections by provider and status (active, paused, error, action_required).
# TYPE integration_connections gauge
integration_connections{provider="evn",status="active"} 3
integration_connections{provider="evn",status="error"} 1
# HELP integration_sync_lag_seconds How long the most overdue due sync of an active connection has waited past its time, by provider (0: none).
# TYPE integration_sync_lag_seconds gauge
integration_sync_lag_seconds{provider="evn"} 4000
# HELP integration_dependency_up 1 when the dependency answers.
# TYPE integration_dependency_up gauge
integration_dependency_up{dependency="postgres"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "integration_connections", "integration_sync_lag_seconds", "integration_dependency_up"); err != nil {
		t.Fatal(err)
	}
	if f.reads != 1 {
		t.Fatalf("read %d times", f.reads)
	}
}

func TestCollectorSaysWhenTheDatabaseIsAway(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(NewCollector(&fake{err: errors.New("down")}, 0))
	want := "# HELP integration_dependency_up 1 when the dependency answers.\n# TYPE integration_dependency_up gauge\nintegration_dependency_up{dependency=\"postgres\"} 0\n"
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "integration_dependency_up"); err != nil {
		t.Fatal(err)
	}
}

func TestSyncsAreCountedByProviderAndResult(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	s := NewSyncs(reg)
	s.Observe("evn", "ok", 0, 5)
	s.Observe("evn", "ok", 0, 0)
	s.Observe("evn", "auth_failed", 0, 0)
	s.Observe("", "credentials_unreadable", 0, 0)
	s.Took("evn", 2*time.Second)
	s.Took("evn", 0) // nothing to record
	if testutil.ToFloat64(s.total.WithLabelValues("evn", "ok")) != 2 || testutil.ToFloat64(s.total.WithLabelValues("evn", "auth_failed")) != 1 || testutil.ToFloat64(s.total.WithLabelValues("unknown", "credentials_unreadable")) != 1 {
		t.Fatal("syncs are not counted by provider and result")
	}
	if testutil.ToFloat64(s.records) != 5 {
		t.Fatalf("records %v", testutil.ToFloat64(s.records))
	}
	if n, _ := testutil.GatherAndCount(reg, "integration_sync_duration_seconds"); n != 1 {
		t.Fatalf("duration series %d", n)
	}
	var nilSyncs *Syncs
	nilSyncs.Observe("evn", "ok", 0, 1)
	nilSyncs.Took("evn", time.Second)
}

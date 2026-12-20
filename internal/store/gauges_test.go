package store

import (
	"context"
	"testing"
)

func TestGaugesCountConnectionsPerProviderAndTheirLag(t *testing.T) {
	e := newUsageEnv(t)
	ctx := context.Background()
	healthy, failing, broken := e.conn("{}"), e.conn("{}"), e.conn("{}")
	for _, q := range []struct {
		sql string
		id  string
	}{
		{`UPDATE integration_connections SET last_ok_at = now() - interval '2 hours' WHERE id = $1`, healthy},
		{`UPDATE integration_connections SET fail_count = 3 WHERE id = $1`, failing},
		{`UPDATE integration_connections SET status = 'error' WHERE id = $1`, broken},
		// the healthy one has a sync that was due an hour ago and nobody took it
		{`INSERT INTO integration_sync_state (connection_id, dataset, next_sync_at) VALUES ($1, 'usage', now() - interval '1 hour')`, healthy},
	} {
		if _, err := e.pool.Exec(ctx, q.sql, q.id); err != nil {
			t.Fatal(err)
		}
	}
	g, err := e.st.Gauges(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := g.Providers[e.prov]
	if c == nil {
		t.Fatalf("no stat for %s: %+v", e.prov, g.Providers)
	}
	if c.ByStatus["active"] != 2 || c.ByStatus["error"] != 1 || c.Failing != 1 {
		t.Fatalf("%+v", c)
	}
	if c.SyncLagSeconds < 3500 || c.SyncLagSeconds > 3700 || c.OldestOKSeconds < 7100 || c.OldestOKSeconds > 7300 {
		t.Fatalf("lag %v oldest ok %v", c.SyncLagSeconds, c.OldestOKSeconds)
	}
}

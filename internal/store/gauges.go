package store

import (
	"context"
)

// ConnStat is what one provider's connections look like.
type ConnStat struct {
	// ByStatus counts the connections by status (active, paused, error, action_required).
	ByStatus map[string]int64
	// Failing counts the active connections whose last syncs failed (fail_count > 0).
	Failing int64
	// SyncLagSeconds is how long the most overdue due sync of an active connection has waited past its time (0: none is overdue).
	SyncLagSeconds float64
	// OldestOKSeconds is how long ago the least recently synced active connection last ended well.
	OldestOKSeconds float64
}

// Gauges is the state of the connections per provider, as the metrics show it (read on a scrape).
type Gauges struct {
	Providers map[string]*ConnStat
}

func (g *Gauges) provider(id string) *ConnStat {
	if g.Providers[id] == nil {
		g.Providers[id] = &ConnStat{ByStatus: map[string]int64{}}
	}
	return g.Providers[id]
}

// Gauges reads the state of the connections.
func (s *Store) Gauges(ctx context.Context) (*Gauges, error) {
	g := &Gauges{Providers: map[string]*ConnStat{}}
	rows, err := s.pool.Query(ctx, `SELECT provider_id, status, COUNT(*), COUNT(*) FILTER (WHERE status = 'active' AND fail_count > 0),
			COALESCE(EXTRACT(EPOCH FROM now() - MIN(last_ok_at) FILTER (WHERE status = 'active')), 0)::float8
		FROM integration_connections GROUP BY provider_id, status`)
	if err != nil {
		return nil, wrapDB(err)
	}
	for rows.Next() {
		var p, st string
		var n, failing int64
		var oldest float64
		if err := rows.Scan(&p, &st, &n, &failing, &oldest); err != nil {
			rows.Close()
			return nil, wrapDB(err)
		}
		c := g.provider(p)
		c.ByStatus[st] = n
		c.Failing += failing
		if oldest > c.OldestOKSeconds {
			c.OldestOKSeconds = oldest
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	lag, err := s.pool.Query(ctx, `SELECT c.provider_id, COALESCE(EXTRACT(EPOCH FROM now() - MIN(ss.next_sync_at)), 0)::float8
		FROM integration_sync_state ss JOIN integration_connections c ON c.id = ss.connection_id
		WHERE c.status = 'active' AND ss.next_sync_at < now() AND (ss.lease_until IS NULL OR ss.lease_until < now())
		GROUP BY c.provider_id`)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer lag.Close()
	for lag.Next() {
		var p string
		var secs float64
		if err := lag.Scan(&p, &secs); err != nil {
			return nil, wrapDB(err)
		}
		g.provider(p).SyncLagSeconds = secs
	}
	return g, wrapDB(lag.Err())
}

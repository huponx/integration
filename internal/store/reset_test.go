package store

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

func (e *usageEnv) rows(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// fill gives a connection of the workspace a sync state, a record and a change.
func (e *usageEnv) fill(ws, conn string) {
	e.t.Helper()
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `INSERT INTO integration_sync_state (connection_id, dataset) VALUES ($1, 'daily')`, conn); err != nil {
		e.t.Fatal(err)
	}
	rec := uuid.NewString()
	if _, err := e.pool.Exec(ctx, `INSERT INTO integration_records (id, connection_id, workspace_id, dataset, kind, external_key, payload, payload_hash, occurred_at)
		VALUES ($1,$2,$3,'daily','usage','k','{}','h',now())`, rec, conn, ws); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO integration_changes (connection_id, workspace_id, kind, record_id, op) VALUES ($1,$2,'usage',$3,'upsert')`, conn, ws, rec); err != nil {
		e.t.Fatal(err)
	}
}

func TestResetWorkspace(t *testing.T) {
	e := newUsageEnv(t)
	ctx := context.Background()
	other := uuid.NewString()
	if _, err := e.pool.Exec(ctx, `INSERT INTO workspace_workspaces (id, kind, name, created_by) VALUES ($1,'family','ut-other',$2)`, other, e.user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.pool.Exec(ctx, `DELETE FROM workspace_workspaces WHERE id=$1`, other) })
	c1 := e.conn(`{}`)
	c2 := uuid.NewString()
	if _, err := e.pool.Exec(ctx, `INSERT INTO integration_connections (id, workspace_id, owner_id, provider_id, credentials_sealed) VALUES ($1,$2,$3,$4,'\x01')`, c2, other, e.user, e.prov); err != nil {
		t.Fatal(err)
	}
	e.fill(e.ws, c1)
	e.fill(other, c2)
	counter := e.rows(`SELECT last_id FROM integration_change_counter`)
	providers := e.rows(`SELECT count(*) FROM integration_providers`)

	for i := 0; i < 2; i++ { // the second run is a no-op that still succeeds
		owners, err := e.st.ResetWorkspace(ctx, e.ws)
		if err != nil {
			t.Fatal(err)
		}
		if (i == 0) != (len(owners) == 1) {
			t.Errorf("run %d: owners %v", i+1, owners)
		}
	}
	for _, q := range []string{
		`SELECT count(*) FROM integration_connections WHERE workspace_id = $1`,
		`SELECT count(*) FROM integration_sync_state WHERE connection_id = $1`,
		`SELECT count(*) FROM integration_records WHERE workspace_id = $1`,
		`SELECT count(*) FROM integration_changes WHERE workspace_id = $1`,
	} {
		arg := any(e.ws)
		if q == `SELECT count(*) FROM integration_sync_state WHERE connection_id = $1` {
			arg = c1
		}
		if n := e.rows(q, arg); n != 0 {
			t.Errorf("%s: %d rows left", q, n)
		}
	}
	for _, q := range []string{
		`SELECT count(*) FROM integration_connections WHERE workspace_id = $1`,
		`SELECT count(*) FROM integration_records WHERE workspace_id = $1`,
		`SELECT count(*) FROM integration_changes WHERE workspace_id = $1`,
	} {
		if n := e.rows(q, other); n != 1 {
			t.Errorf("another workspace, %s: %d rows, want 1", q, n)
		}
	}
	if n := e.rows(`SELECT last_id FROM integration_change_counter`); n != counter {
		t.Errorf("the change counter is global: %d, want %d", n, counter)
	}
	if n := e.rows(`SELECT count(*) FROM integration_providers`); n != providers {
		t.Errorf("providers: %d, want %d", n, providers)
	}
}

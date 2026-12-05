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
	t.Cleanup(func() { _, _ = e.pool.Exec(ctx, `DELETE FROM integration_changes WHERE workspace_id=$1`, other) })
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

// workspaceTables are the integration tables that have a workspace_id column: DeleteWorkspace must leave none of them
// a row of the workspace.
func (e *usageEnv) workspaceTables() []string {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT table_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND column_name = 'workspace_id' AND table_name LIKE 'integration\_%' ORDER BY 1`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func TestDeleteWorkspace(t *testing.T) {
	e := newUsageEnv(t)
	ctx := context.Background()
	other := uuid.NewString()
	t.Cleanup(func() {
		_, _ = e.pool.Exec(ctx, `DELETE FROM integration_changes WHERE workspace_id=$1`, other)
		_, _ = e.pool.Exec(ctx, `DELETE FROM integration_audit WHERE workspace_id IN ($1,$2)`, other, e.ws)
	})
	c1 := e.conn(`{}`)
	c2 := uuid.NewString()
	if _, err := e.pool.Exec(ctx, `INSERT INTO integration_connections (id, workspace_id, owner_id, provider_id, credentials_sealed) VALUES ($1,$2,$3,$4,'\x01')`, c2, other, e.user, e.prov); err != nil {
		t.Fatal(err)
	}
	e.fill(e.ws, c1)
	e.fill(other, c2)
	for _, w := range []string{e.ws, other} {
		if _, err := e.pool.Exec(ctx, `INSERT INTO integration_audit (workspace_id, action) VALUES ($1,'x')`, w); err != nil {
			t.Fatal(err)
		}
	}
	tables := e.workspaceTables()
	if len(tables) < 4 {
		t.Fatalf("expected the integration tables with a workspace_id, got %v", tables)
	}
	for i := 0; i < 2; i++ { // idempotent
		if _, err := e.st.DeleteWorkspace(ctx, e.ws); err != nil {
			t.Fatal(err)
		}
	}
	for _, tb := range tables {
		if n := e.rows(`SELECT count(*) FROM `+tb+` WHERE workspace_id = $1`, e.ws); n != 0 {
			t.Errorf("%s: %d rows of the deleted workspace left", tb, n)
		}
		if n := e.rows(`SELECT count(*) FROM `+tb+` WHERE workspace_id = $1`, other); n == 0 {
			t.Errorf("%s: the other workspace lost its rows", tb)
		}
	}
	if n := e.rows(`SELECT count(*) FROM integration_sync_state WHERE connection_id = $1`, c1); n != 0 {
		t.Errorf("sync state left: %d", n)
	}
}

func TestPurgeUser(t *testing.T) {
	e := newUsageEnv(t)
	ctx := context.Background()
	t.Cleanup(func() { _, _ = e.pool.Exec(ctx, `DELETE FROM integration_audit WHERE workspace_id=$1`, e.ws) })
	c1, c2 := e.conn(`{}`), e.conn(`{}`)
	e.fill(e.ws, c1)
	e.fill(e.ws, c2)
	// the audit row of an action of the user keeps its place but loses the user
	if _, err := e.pool.Exec(ctx, `INSERT INTO integration_audit (workspace_id, actor_id, action) VALUES ($1,$2,'connection.updated')`, e.ws, e.user); err != nil {
		t.Fatal(err)
	}
	n, done, err := e.st.PurgeUser(ctx, e.user, 1)
	if err != nil || n != 1 || done {
		t.Fatalf("first batch: n=%d done=%v err=%v", n, done, err)
	}
	n, done, err = e.st.PurgeUser(ctx, e.user, 1)
	if err != nil || n != 1 || done {
		t.Fatalf("second batch: n=%d done=%v err=%v", n, done, err)
	}
	if n, done, err = e.st.PurgeUser(ctx, e.user, 1); err != nil || n != 0 || !done {
		t.Fatalf("third batch: n=%d done=%v err=%v", n, done, err)
	}
	if n := e.rows(`SELECT count(*) FROM integration_connections WHERE owner_id = $1`, e.user); n != 0 {
		t.Errorf("%d connections left", n)
	}
	if n := e.rows(`SELECT count(*) FROM integration_records WHERE workspace_id = $1`, e.ws); n != 0 {
		t.Errorf("%d records left", n)
	}
	if n := e.rows(`SELECT count(*) FROM integration_audit WHERE actor_id = $1`, e.user); n != 0 {
		t.Errorf("%d audit rows still name the user", n)
	}
	if n := e.rows(`SELECT count(*) FROM integration_audit WHERE workspace_id = $1 AND action = 'connection.updated'`, e.ws); n != 1 {
		t.Errorf("the audit row was deleted: %d", n)
	}
}

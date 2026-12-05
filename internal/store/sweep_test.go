package store

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/huponx/gocommon/workspaceclient"
)

// only is the List of a Sweeper restricted to the workspaces of one test: the tests share a database, and the sweep must
// not remove the rows other tests keep for workspaces nobody registered in their fake directory.
func (e *usageEnv) only(ids ...string) func(context.Context, string, int) ([]string, error) {
	set := map[string]bool{}
	for _, id := range ids {
		set[id] = true
	}
	return func(ctx context.Context, after string, limit int) ([]string, error) {
		var out []string
		for len(out) < limit {
			page, err := e.st.WorkspaceIDs(ctx, after, 500)
			if err != nil || len(page) == 0 {
				return out, err
			}
			after = page[len(page)-1]
			for _, id := range page {
				if set[id] && len(out) < limit {
					out = append(out, id)
				}
			}
		}
		return out, nil
	}
}

func (e *usageEnv) sweeper(dir workspaceclient.Directory, ids ...string) workspaceclient.Sweeper {
	return workspaceclient.Sweeper{
		Dir:  dir,
		List: e.only(ids...),
		Remove: func(ctx context.Context, id string) error {
			_, err := e.st.DeleteWorkspace(ctx, id)
			return err
		},
	}
}

func TestSweepRemovesTheDataOfAWorkspaceThatNoLongerExists(t *testing.T) {
	e := newUsageEnv(t)
	ctx := context.Background()
	gone, alive := e.ws, uuid.NewString()
	aliveConn := uuid.NewString()
	t.Cleanup(func() {
		_, _ = e.pool.Exec(ctx, `DELETE FROM integration_changes WHERE workspace_id IN ($1,$2)`, gone, alive)
		_, _ = e.pool.Exec(ctx, `DELETE FROM integration_audit WHERE workspace_id IN ($1,$2)`, gone, alive)
	})
	c1 := e.conn(`{}`)
	if _, err := e.pool.Exec(ctx, `INSERT INTO integration_connections (id, workspace_id, owner_id, provider_id, credentials_sealed) VALUES ($1,$2,$3,$4,'\x01')`, aliveConn, alive, e.user, e.prov); err != nil {
		t.Fatal(err)
	}
	e.fill(gone, c1)
	e.fill(alive, aliveConn)
	for _, ws := range []string{gone, alive} {
		if _, err := e.pool.Exec(ctx, `INSERT INTO integration_audit (workspace_id, action) VALUES ($1, 'test')`, ws); err != nil {
			t.Fatal(err)
		}
	}
	tables := e.workspaceTables()
	kept := map[string]int{}
	for _, tb := range tables {
		kept[tb] = e.rows(`SELECT count(*) FROM `+tb+` WHERE workspace_id = $1`, alive)
	}

	dir := workspaceclient.NewFakeDirectory()
	dir.AddWorkspace(alive, workspaceclient.Family, "alive") // `gone` is not known to the workspace service
	res, err := e.sweeper(dir, gone, alive).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 1 || res.Removed[0] != gone {
		t.Fatalf("removed %v, want only %s", res.Removed, gone)
	}
	for _, tb := range tables {
		if n := e.rows(`SELECT count(*) FROM `+tb+` WHERE workspace_id = $1`, gone); n != 0 {
			t.Errorf("%s: %d rows of the deleted workspace left", tb, n)
		}
		if n := e.rows(`SELECT count(*) FROM `+tb+` WHERE workspace_id = $1`, alive); n != kept[tb] {
			t.Errorf("%s of the workspace that exists: %d rows, want %d", tb, n, kept[tb])
		}
	}
	if n := e.rows(`SELECT count(*) FROM integration_sync_state WHERE connection_id = $1`, c1); n != 0 {
		t.Errorf("%d sync states of the deleted workspace left", n)
	}
	// a second run has nothing left to remove
	if res, err = e.sweeper(dir, gone, alive).Run(ctx); err != nil || len(res.Removed) != 0 {
		t.Fatalf("second run: %+v %v", res, err)
	}
}

func TestSweepRemovesNothingWhenTheWorkspaceServiceFails(t *testing.T) {
	e := newUsageEnv(t)
	ctx := context.Background()
	e.conn(`{}`)
	dir := workspaceclient.NewFakeDirectory()
	dir.Err = errors.New("workspace service down")
	if _, err := e.sweeper(dir, e.ws).Run(ctx); err == nil {
		t.Fatal("the error of the directory must stop the run")
	}
	if n := e.rows(`SELECT count(*) FROM integration_connections WHERE workspace_id = $1`, e.ws); n != 1 {
		t.Errorf("%d connections left, want 1: nothing may be removed on a failed directory", n)
	}
}

// WorkspaceIDs must find a workspace that has rows in a table that is not integration_connections.
func TestWorkspaceIDsCoversEveryTableWithAWorkspace(t *testing.T) {
	e := newUsageEnv(t)
	ctx := context.Background()
	onlyAudit, onlyChange := uuid.NewString(), uuid.NewString()
	t.Cleanup(func() {
		_, _ = e.pool.Exec(ctx, `DELETE FROM integration_audit WHERE workspace_id = $1`, onlyAudit)
		_, _ = e.pool.Exec(ctx, `DELETE FROM integration_changes WHERE workspace_id = $1`, onlyChange)
	})
	if _, err := e.pool.Exec(ctx, `INSERT INTO integration_audit (workspace_id, action) VALUES ($1, 'test')`, onlyAudit); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO integration_changes (connection_id, workspace_id, kind, record_id, op) VALUES ($1,$2,'usage',$3,'upsert')`, uuid.NewString(), onlyChange, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	after := ""
	for {
		page, err := e.st.WorkspaceIDs(ctx, after, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for i, id := range page {
			if i > 0 && id <= page[i-1] {
				t.Fatalf("ids must be ascending and distinct: %v", page)
			}
			found[id] = true
		}
		after = page[len(page)-1]
	}
	if !found[onlyAudit] {
		t.Error("a workspace with rows only in integration_audit is not listed")
	}
	if !found[onlyChange] {
		t.Error("a workspace with rows only in integration_changes is not listed")
	}
}

package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/integration/internal/worker"
	"go.uber.org/zap"
)

// A user deleted in identity loses their connections and the worker marks them purged; a live user keeps theirs.
func TestPurgeDeletedUsers(t *testing.T) {
	e := newEnv(t, newFakeEVN(t))
	ctx := context.Background()
	live := uuid.NewString()
	if _, err := e.pool.Exec(ctx, `INSERT INTO integration_providers (id, name, spec) VALUES ($1,'Purge test','{}')`, e.prov); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{e.user, live} {
		if _, err := e.pool.Exec(ctx, `INSERT INTO integration_connections (id, workspace_id, owner_id, provider_id, credentials_sealed) VALUES ($1,$2,$3,$4,'\x01')`,
			uuid.NewString(), e.ws, owner, e.prov); err != nil {
			t.Fatal(err)
		}
	}
	p := identityclient.NewFakePurger()
	p.Delete(e.user, time.Now())
	w := worker.New(worker.Deps{Store: e.st, Log: zap.NewNop(), Purger: p})
	for i := 0; i < 2; i++ { // the second pass finds nothing to do
		if err := w.PurgeDeletedUsers(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM integration_connections WHERE owner_id = $1`, e.user).Scan(&n); err != nil || n != 0 {
		t.Fatalf("connections of the deleted user: %d %v", n, err)
	}
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM integration_connections WHERE owner_id = $1`, live).Scan(&n); err != nil || n != 1 {
		t.Fatalf("connections of the live user: %d %v", n, err)
	}
	if !p.Marked(worker.PurgeService, e.user) {
		t.Fatal("the user was not marked purged")
	}
}

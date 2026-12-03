package store

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests need a database migrated to V82 or later: INTEGRATION_TEST_POSTGRES_URL. They create their own workspace and
// provider and delete what they made.

type usageEnv struct {
	t    *testing.T
	pool *pgxpool.Pool
	st   *Store
	ws   string
	user string
	prov string
}

func newUsageEnv(t *testing.T) *usageEnv {
	t.Helper()
	url := os.Getenv("INTEGRATION_TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("INTEGRATION_TEST_POSTGRES_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var uid string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM identity_users LIMIT 1`).Scan(&uid); err != nil {
		t.Skip("no identity user")
	}
	e := &usageEnv{t: t, pool: pool, st: NewFromPool(pool, nil), ws: uuid.NewString(), user: uid, prov: "ut" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")}
	if _, err := pool.Exec(ctx, `INSERT INTO workspace_workspaces (id, kind, name, created_by) VALUES ($1,'family','ut-usage',$2)`, e.ws, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO integration_providers (id, name, spec) VALUES ($1,'Test EVN','{}')`, e.prov); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM workspace_workspaces WHERE id=$1`, e.ws)
		_, _ = pool.Exec(ctx, `DELETE FROM integration_connections WHERE provider_id=$1`, e.prov)
		_, _ = pool.Exec(ctx, `DELETE FROM integration_providers WHERE id=$1`, e.prov)
	})
	return e
}

func (e *usageEnv) conn(settings string) string {
	e.t.Helper()
	id := uuid.NewString()
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO integration_connections (id, workspace_id, owner_id, provider_id, label, consumer_settings)
		VALUES ($1,$2,$3,$4,'Home',$5::jsonb)`, id, e.ws, e.user, e.prov, settings); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *usageEnv) setSettings(conn, settings string) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), `UPDATE integration_connections SET consumer_settings=$2::jsonb WHERE id=$1`, conn, settings); err != nil {
		e.t.Fatal(err)
	}
}

// usage stores one record; day is YYYY-MM-DD, meter one of the meters of the connection.
func (e *usageEnv) usage(conn, meter, day, gran string, kwh float64) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO integration_records (connection_id, workspace_id, dataset, kind, external_key, payload, payload_hash, occurred_at)
		VALUES ($1,$2,'daily','usage',$3,$4::jsonb,$3,now())`, conn, e.ws, meter+"|"+gran+"|"+day,
		fmt.Sprintf(`{"meterId":%q,"granularity":%q,"periodStart":%q,"quantity":%v,"unit":"kWh"}`, meter, gran, day, kwh)); err != nil {
		e.t.Fatal(err)
	}
}

func thresholds(as []UsageAlert) []float64 {
	var out []float64
	for _, a := range as {
		out = append(out, a.ThresholdKwh)
	}
	return out
}

func eq(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

var noon = time.Date(2026, 5, 20, 5, 0, 0, 0, time.UTC) // 12:00 in Ho Chi Minh

func TestUsageThresholdsOnce(t *testing.T) {
	e := newUsageEnv(t)
	ctx := context.Background()
	c := e.conn(`{"evn":{"alerts":{"monthKwh":[300,200,100]}}}`)
	e.usage(c, "m1", "2026-05-01", "day", 120)
	e.usage(c, "m2", "2026-05-02", "day", 90.5) // another meter of the connection counts
	got, err := e.st.UsageThresholds(ctx, c, "2026-05", noon)
	if err != nil {
		t.Fatal(err)
	}
	if !eq(thresholds(got), []float64{100, 200}) {
		t.Fatalf("first: %+v", got)
	}
	if a := got[0]; a.OwnerID != e.user || a.ProviderName != "Test EVN" || a.Label != "Home" || a.Month != "2026-05" || a.TotalKwh != 210.5 || a.ConnectionID != c {
		t.Fatalf("alert: %+v", a)
	}
	// the next sync tells nothing again
	if got, _ := e.st.UsageThresholds(ctx, c, "2026-05", noon); len(got) != 0 {
		t.Fatalf("again: %+v", got)
	}
	// more consumption crosses the next one only
	e.usage(c, "m1", "2026-05-03", "day", 100)
	if got, _ := e.st.UsageThresholds(ctx, c, "2026-05", noon); !eq(thresholds(got), []float64{300}) {
		t.Fatalf("third: %+v", got)
	}
	// a threshold added later (and already passed) is told once; hour records and other months do not count
	e.usage(c, "m1", "2026-05-03T01:00:00Z", "hour", 1000)
	e.usage(c, "m1", "2026-04-30", "day", 1000)
	e.setSettings(c, `{"evn":{"alerts":{"monthKwh":[300,250,5000]}}}`)
	if got, _ := e.st.UsageThresholds(ctx, c, "2026-05", noon); !eq(thresholds(got), []float64{250}) {
		t.Fatalf("new threshold: %+v", got)
	}
	// a new month starts from zero
	june := time.Date(2026, 6, 2, 5, 0, 0, 0, time.UTC)
	e.usage(c, "m1", "2026-06-01", "day", 400)
	if got, _ := e.st.UsageThresholds(ctx, c, "2026-06", june); !eq(thresholds(got), []float64{250, 300}) {
		t.Fatalf("june: %+v", got)
	}
}

func TestUsageThresholdsOnlyTheCurrentMonth(t *testing.T) {
	e := newUsageEnv(t)
	ctx := context.Background()
	c := e.conn(`{"evn":{"alerts":{"monthKwh":[100]}}}`)
	e.usage(c, "m1", "2026-04-10", "day", 500)
	e.usage(c, "m1", "2026-05-10", "day", 500)
	for _, m := range []string{"2026-04", "2026-06", "2025-05", ""} {
		if got, err := e.st.UsageThresholds(ctx, c, m, noon); err != nil || len(got) != 0 {
			t.Fatalf("month %q: %+v %v", m, got, err)
		}
	}
	// the month is the one of Ho Chi Minh: 18:00 UTC on May 31 is June 1 there
	if got, _ := e.st.UsageThresholds(ctx, c, "2026-05", time.Date(2026, 5, 31, 18, 0, 0, 0, time.UTC)); len(got) != 0 {
		t.Fatalf("ended month: %+v", got)
	}
	if got, _ := e.st.UsageThresholds(ctx, c, "2026-05", time.Date(2026, 5, 31, 16, 0, 0, 0, time.UTC)); len(got) != 1 {
		t.Fatalf("last evening of the month: %+v", got)
	}
}

func TestUsageThresholdsIsolatedAndBadSettings(t *testing.T) {
	e := newUsageEnv(t)
	ctx := context.Background()
	a := e.conn(`{"evn":{"alerts":{"monthKwh":[100]}}}`)
	b := e.conn(`{"evn":{"alerts":{"monthKwh":[100]}}}`)
	none := e.conn(`{}`)
	e.usage(a, "m1", "2026-05-01", "day", 150)
	e.usage(none, "m1", "2026-05-01", "day", 150)
	if got, _ := e.st.UsageThresholds(ctx, b, "2026-05", noon); len(got) != 0 {
		t.Fatalf("other connection's usage counted: %+v", got)
	}
	if got, _ := e.st.UsageThresholds(ctx, a, "2026-05", noon); len(got) != 1 {
		t.Fatalf("a: %+v", got)
	}
	if got, _ := e.st.UsageThresholds(ctx, none, "2026-05", noon); len(got) != 0 {
		t.Fatalf("no alerts: %+v", got)
	}
	if got, err := e.st.UsageThresholds(ctx, uuid.NewString(), "2026-05", noon); err != nil || len(got) != 0 {
		t.Fatalf("unknown connection: %+v %v", got, err)
	}
	bad := e.conn(`{"evn":{"alerts":{"monthKwh":["50", -5, 0, null, true, {"a":1}, 120, 120, 1e400]}}}`)
	e.usage(bad, "m1", "2026-05-01", "day", 150)
	if got, err := e.st.UsageThresholds(ctx, bad, "2026-05", noon); err != nil || !eq(thresholds(got), []float64{120}) {
		t.Fatalf("bad entries are ignored, the good one counts once: %+v %v", got, err)
	}
	for _, s := range []string{`{"evn":{"alerts":{"monthKwh":"100"}}}`, `{"evn":{"alerts":[1]}}`, `{"evn":"x"}`, `[]`, `{"evn":{"alerts":{"monthKwh":{"a":1}}}}`} {
		e.setSettings(bad, s)
		if got, err := e.st.UsageThresholds(ctx, bad, "2026-05", noon); err != nil || len(got) != 0 {
			t.Fatalf("%s: %+v %v", s, got, err)
		}
	}
	// at most 5: the sixth valid one is not read
	e.setSettings(bad, `{"evn":{"alerts":{"monthKwh":[900,800,700,600,500,10]}}}`)
	if got, _ := e.st.UsageThresholds(ctx, bad, "2026-05", noon); len(got) != 0 {
		t.Fatalf("sixth threshold: %+v", got)
	}
}

func TestParseUsageThresholds(t *testing.T) {
	got := parseUsageThresholds([]byte(`{"evn":{"alerts":{"monthKwh":[300,"x",-1,0,200.5,200.5,100,50,40,30]}}}`))
	if !eq(got, []float64{40, 50, 100, 200.5, 300}) {
		t.Fatalf("%v", got)
	}
}

func TestUsageThresholdsConcurrentNotifyOnce(t *testing.T) {
	e := newUsageEnv(t)
	c := e.conn(`{"evn":{"alerts":{"monthKwh":[10,20,30]}}}`)
	e.usage(c, "m1", "2026-05-01", "day", 100)
	var mu sync.Mutex
	var all []float64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := e.st.UsageThresholds(context.Background(), c, "2026-05", noon)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			all = append(all, thresholds(got)...)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(all) != 3 {
		t.Fatalf("each threshold must be handed out once, got %v", all)
	}
}

func TestForgetUsageAlertHandsTheThresholdOverAgain(t *testing.T) {
	e := newUsageEnv(t)
	ctx := context.Background()
	c := e.conn(`{"evn":{"alerts":{"monthKwh":[100]}}}`)
	e.usage(c, "m1", "2026-05-01", "day", 120)
	first, err := e.st.UsageThresholds(ctx, c, "2026-05", noon)
	if err != nil || !eq(thresholds(first), []float64{100}) {
		t.Fatalf("first check: %v %v", first, err)
	}
	if again, _ := e.st.UsageThresholds(ctx, c, "2026-05", noon); len(again) != 0 {
		t.Fatalf("a threshold is handed over once: %v", again)
	}
	// the notification could not be sent: the threshold is taken back and the next check hands it over again
	if err := e.st.ForgetUsageAlert(ctx, c, first[0].Month, first[0].ThresholdKwh); err != nil {
		t.Fatal(err)
	}
	if retry, _ := e.st.UsageThresholds(ctx, c, "2026-05", noon); !eq(thresholds(retry), []float64{100}) {
		t.Fatalf("after the send failed the threshold must come back: %v", retry)
	}
}

func TestPurgeAuditKeepsTheRecentRows(t *testing.T) {
	e := newUsageEnv(t)
	ctx := context.Background()
	mark := "purge-" + uuid.NewString()
	if _, err := e.pool.Exec(ctx, `INSERT INTO integration_audit (workspace_id, action, detail, created_at) VALUES
		($1, 'connection.updated', $2, now() - interval '366 days'), ($1, 'connection.updated', $2, now() - interval '364 days')`, e.ws, mark); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM integration_audit WHERE detail = $1`, mark)
	})
	if _, err := e.st.PurgeAudit(ctx, 365*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM integration_audit WHERE detail = $1 AND created_at < now() - interval '365 days'`, mark).Scan(&left); err != nil || left != 0 {
		t.Errorf("old rows left: %d (%v)", left, err)
	}
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM integration_audit WHERE detail = $1`, mark).Scan(&left); err != nil || left != 1 {
		t.Errorf("recent rows: %d (%v)", left, err)
	}
}

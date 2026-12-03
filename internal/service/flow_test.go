package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/authn"
	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/gocommon/realtime"
	"github.com/huponx/gocommon/sealer"
	"github.com/huponx/gocommon/workspaceclient"
	"github.com/huponx/integration/internal/live"
	"github.com/huponx/integration/internal/notify"
	"github.com/huponx/integration/internal/provider"
	"github.com/huponx/integration/internal/store"
	"github.com/huponx/integration/internal/worker"
	integrationv1 "github.com/huponx/protogen/go/integration/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// These tests need a database migrated to V78 or later: INTEGRATION_TEST_POSTGRES_URL. They create their own workspace
// and provider and delete what they made.

const password = "Sup3r-Secret-Pw!"

type memberStub struct{}

func (memberStub) Require(context.Context, string) (workspaceclient.Membership, error) {
	return workspaceclient.Membership{Role: workspaceclient.Owner, Kind: workspaceclient.Family}, nil
}

// fakeCourier records what the notifier sends to courier.
type fakeCourier struct {
	mu   sync.Mutex
	reqs []notifyclient.Request
}

func (f *fakeCourier) Notify(_ context.Context, r notifyclient.Request) (notifyclient.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, r)
	return notifyclient.Result{Queued: 1}, nil
}

func (f *fakeCourier) sent() []notifyclient.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]notifyclient.Request(nil), f.reqs...)
}

type fakeEVN struct {
	srv     *httptest.Server
	amount  atomic.Int64
	logins  atomic.Int32
	mu      sync.Mutex
	headers []string
}

func newFakeEVN(t *testing.T) *fakeEVN {
	f := &fakeEVN{}
	f.amount.Store(150000)
	mux := http.NewServeMux()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		f.logins.Add(1)
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b["password"] != password {
			http.Error(w, `{"message":"bad credentials"}`, 401)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok-abcdef123456"}`))
	})
	mux.HandleFunc("/bills", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-abcdef123456" {
			http.Error(w, "no", 403)
			return
		}
		fmt.Fprintf(w, `{"data":[{"year":2026,"month":3,"totalAmount":%d},{"year":2026,"month":2,"totalAmount":99000}]}`, f.amount.Load())
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEVN) spec() string {
	h := strings.TrimPrefix(f.srv.URL, "http://")
	return `{"allowedHosts":["` + h + `"],
	 "fields":[{"key":"username"},{"key":"password","secret":true},{"key":"customerCode"}],
	 "auth":[{"request":{"method":"POST","url":"http://` + h + `/login","json":{"username":"{{username}}","password":"{{password}}"}},"extract":{"token":"$.access_token"}}],
	 "datasets":[{"id":"bills","kind":"invoice","every":"6h","steps":[{"request":{"url":"http://` + h + `/bills?code={{customerCode}}","headers":{"Authorization":"Bearer {{token}}"}},
	   "list":"$.data[*] || $[*]","map":{"externalKey":"concat({{customerCode}},'-',$.year,'-',pad($.month,2))","name":"concat('Bill ',$.month,'/',$.year)",
	   "period":"concat($.year,'-',pad($.month,2))","amountMinor":"int($.totalAmount)","currency":"'VND'"}}]}]}`
}

type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	st       *store.Store
	svc      *Service
	ws       string
	user     string
	prov     string
	logs     *observer.ObservedLogs
	worker   *worker.Worker
	notifier *notify.Notifier
	courier  *fakeCourier
	clock    *time.Time
	user_    context.Context
	admin    context.Context
	billC    context.Context
}

func newEnv(t *testing.T, fake *fakeEVN) *env {
	t.Helper()
	url := os.Getenv("INTEGRATION_TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("INTEGRATION_TEST_POSTGRES_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx := context.Background()
	var uid string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM identity_users LIMIT 1`).Scan(&uid); err != nil {
		t.Skip("no identity user")
	}
	ws := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO workspace_workspaces (id, kind, name, created_by) VALUES ($1,'family','it-test',$2)`, ws, uid); err != nil {
		t.Fatal(err)
	}
	prov := "it" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM integration_changes WHERE workspace_id=$1`, ws)
		_, _ = pool.Exec(ctx, `DELETE FROM workspace_workspaces WHERE id=$1`, ws)
		_, _ = pool.Exec(ctx, `DELETE FROM integration_connections WHERE provider_id=$1`, prov)
		_, _ = pool.Exec(ctx, `DELETE FROM integration_providers WHERE id=$1`, prov)
	})
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	seal, err := sealer.New([]string{"k1:" + base64.StdEncoding.EncodeToString(key)})
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewFromPool(pool, seal)
	st.SetConsumers("bill")
	now := time.Now()
	e := &env{t: t, pool: pool, st: st, ws: ws, user: uid, prov: prov, clock: &now}
	st.SetClock(func() time.Time { return *e.clock })
	engine := provider.New(true)
	engine.Now = func() time.Time { return *e.clock }
	e.svc = New(st, memberStub{}, engine, map[string]string{"billing-dev": "bill"}, WithManualSyncGap(time.Second))
	core, logs := observer.New(zap.DebugLevel)
	e.logs = logs
	e.courier = &fakeCourier{}
	e.notifier = notify.New(e.courier, zap.New(core), notify.WithOrigin("https://bill.example.com"))
	e.worker = worker.New(worker.Deps{Store: st, Engine: engine, Log: zap.New(core), Notifier: e.notifier, Config: worker.Config{Lease: time.Minute, Batch: 50, Concurrency: 2, MaxFailuresPerDay: 12, WorkspaceID: ws}})
	e.user_ = authn.WithPrincipal(ctx, &authn.Principal{Subject: uid, ClientID: "web"})
	e.admin = e.user_
	e.billC = authn.WithPrincipal(ctx, &authn.Principal{Subject: "billing-dev", ClientID: "billing-dev"})
	return e
}

func (e *env) putProvider(fake *fakeEVN, enabled bool) (*integrationv1.AdminPutProviderResponse, error) {
	return e.svc.AdminPutProvider(e.admin, &integrationv1.AdminPutProviderRequest{ProviderId: e.prov, Name: "Fake EVN", Enabled: enabled, SpecJson: fake.spec()})
}

func (e *env) tick() {
	e.t.Helper()
	if err := e.worker.Tick(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

// changes is ListChanges for the consumer bill, after the cursor, with only the changes of this test's workspace: a database
// shared with a running stack holds the changes of real connections too.
func (e *env) changes(after int64) (*integrationv1.ListChangesResponse, error) {
	r, err := e.svc.ListChanges(e.billC, &integrationv1.ListChangesRequest{Consumer: "bill", AfterId: after, Limit: 500})
	if err != nil {
		return nil, err
	}
	mine := r.Changes[:0]
	for _, c := range r.Changes {
		if c.WorkspaceId == e.ws {
			mine = append(mine, c)
		}
	}
	r.Changes = mine
	return r, nil
}

func reasonOf(err error) string {
	if err == nil {
		return ""
	}
	r, _ := apperror.ReasonOf(apperror.From(err).GRPCStatus())
	return r
}

func TestFlow(t *testing.T) {
	fake := newFakeEVN(t)
	e := newEnv(t, fake)

	// a provider is saved disabled, cannot be enabled before a test passes, and a failed test does not unlock it
	if _, err := e.putProvider(fake, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.putProvider(fake, true); reasonOf(err) != store.ReasonProviderNotTested {
		t.Fatalf("enable before test: %v", err)
	}
	bad, err := e.svc.AdminTestProvider(e.admin, &integrationv1.AdminTestProviderRequest{ProviderId: e.prov, Values: map[string]string{"username": "u", "password": "wrong-password", "customerCode": "C1"}})
	if err != nil || bad.Ok || bad.ErrorReason != "auth_failed" {
		t.Fatalf("bad login test: %+v %v", bad, err)
	}
	if _, err := e.putProvider(fake, true); reasonOf(err) != store.ReasonProviderNotTested {
		t.Fatalf("enable after failed test: %v", err)
	}
	good, err := e.svc.AdminTestProvider(e.admin, &integrationv1.AdminTestProviderRequest{ProviderId: e.prov, Values: map[string]string{"username": "u", "password": password, "customerCode": "C1"}})
	if err != nil || !good.Ok || len(good.Samples) != 2 || good.RecordCount != 2 {
		t.Fatalf("test: %+v %v", good, err)
	}
	if b, _ := json.Marshal(good); strings.Contains(string(b), password) || strings.Contains(string(b), "tok-abcdef") {
		t.Fatalf("the test response leaks a secret: %s", b)
	}
	if _, err := e.putProvider(fake, true); err != nil {
		t.Fatalf("enable after test: %v", err)
	}
	// a changed spec is a new version that has to be tested again
	changed := strings.Replace(fake.spec(), `"every":"6h"`, `"every":"3h"`, 1)
	if _, err := e.svc.AdminPutProvider(e.admin, &integrationv1.AdminPutProviderRequest{ProviderId: e.prov, Name: "Fake EVN", Enabled: true, SpecJson: changed}); reasonOf(err) != store.ReasonProviderNotTested {
		t.Fatalf("changed spec enabled untested: %v", err)
	}
	got, err := e.svc.AdminGetProvider(e.admin, &integrationv1.AdminGetProviderRequest{ProviderId: e.prov})
	if err != nil || got.Provider.SpecVersion != 1 || len(got.History) != 1 {
		t.Fatalf("%+v %v", got, err)
	}

	// the user sees the provider with its form and no spec
	lp, _ := e.svc.ListProviders(e.user_, &integrationv1.ListProvidersRequest{})
	found := false
	for _, p := range lp.Providers {
		if p.Id == e.prov {
			found = true
			if len(p.Fields) != 3 || !p.Fields[1].Secret {
				t.Fatalf("fields: %+v", p.Fields)
			}
		}
	}
	if !found {
		t.Fatal("enabled provider not listed")
	}

	// connect: consumer opt-in with settings; the answer has no credential
	cc, err := e.svc.CreateConnection(e.user_, &integrationv1.CreateConnectionRequest{WorkspaceId: e.ws, ProviderId: e.prov, Label: "home",
		Values: map[string]string{"username": "u", "password": password, "customerCode": "C1"}, Consumers: []string{"bill"},
		ConsumerSettingsJson: `{"bill":{"direction":"payable","visibility":"shared"}}`})
	if err != nil {
		t.Fatal(err)
	}
	c := cc.Connection
	if b, _ := json.Marshal(cc); strings.Contains(string(b), password) || !c.HasCredentials || c.Params["customerCode"] != "C1" || c.Params["password"] != "" {
		t.Fatalf("connection: %s", b)
	}
	if _, err := e.svc.CreateConnection(e.user_, &integrationv1.CreateConnectionRequest{WorkspaceId: e.ws, ProviderId: e.prov,
		Values: map[string]string{"username": "u"}}); reasonOf(err) != store.ReasonInvalidField {
		t.Fatalf("missing password: %v", err)
	}
	if _, err := e.svc.CreateConnection(e.user_, &integrationv1.CreateConnectionRequest{WorkspaceId: e.ws, ProviderId: e.prov,
		Values: map[string]string{"username": "u", "password": "x", "customerCode": "C"}, Consumers: []string{"nope"}}); reasonOf(err) != store.ReasonConsumerUnknown {
		t.Fatalf("unknown consumer: %v", err)
	}

	// first sync: two invoices and two changes
	e.tick()
	recs, err := e.svc.ListRecords(e.user_, &integrationv1.ListRecordsRequest{WorkspaceId: e.ws, ConnectionId: c.Id, Kind: "invoice"})
	if err != nil || len(recs.Records) != 2 {
		t.Fatalf("records: %v %v", recs, err)
	}
	ch, err := e.changes(0)
	if err != nil || len(ch.Changes) != 2 || ch.Changes[0].OwnerId != e.user || ch.MaxAvailableId < ch.Changes[1].Id {
		t.Fatalf("changes: %+v %v", ch, err)
	}
	gr, err := e.svc.GetRecords(e.billC, &integrationv1.GetRecordsRequest{Consumer: "bill", Ids: []string{ch.Changes[0].RecordId, "not-a-uuid"}})
	if err != nil || len(gr.Records) != 1 || !strings.Contains(gr.Records[0].PayloadJson, `"_settings":{"direction":"payable"`) || !strings.Contains(gr.Records[0].PayloadJson, `"_provider":{"id":"`+e.prov+`","name":"Fake EVN"}`) {
		t.Fatalf("get records: %+v %v", gr, err)
	}
	// who may read: the consumer comes from the client, not from the request
	if _, err := e.svc.ListChanges(e.billC, &integrationv1.ListChangesRequest{Consumer: "evn"}); err == nil {
		t.Fatal("a client must not read as another consumer")
	}
	if _, err := e.svc.ListChanges(e.user_, &integrationv1.ListChangesRequest{Consumer: "bill"}); err == nil {
		t.Fatal("an unmapped client must not read changes")
	}

	// a later sync with nothing new writes no change; a changed amount writes exactly one
	*e.clock = e.clock.Add(7 * time.Hour)
	e.tick()
	after := func() *integrationv1.ListChangesResponse {
		r, err := e.changes(ch.Changes[1].Id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := after(); len(r.Changes) != 0 {
		t.Fatalf("unchanged data wrote %d changes", len(r.Changes))
	}
	fake.amount.Store(160000)
	*e.clock = e.clock.Add(7 * time.Hour)
	e.tick()
	if r := after(); len(r.Changes) != 1 {
		t.Fatalf("changed amount wrote %d changes", len(r.Changes))
	}

	// a connection that did not opt in is invisible to the consumer
	if _, err := e.svc.UpdateConnection(e.user_, &integrationv1.UpdateConnectionRequest{WorkspaceId: e.ws, ConnectionId: c.Id, SetConsumers: true}); err != nil {
		t.Fatal(err)
	}
	if r, _ := e.changes(0); len(r.Changes) != 0 {
		t.Fatal("opted-out connection still readable")
	}
	if g, _ := e.svc.GetRecords(e.billC, &integrationv1.GetRecordsRequest{Consumer: "bill", Ids: []string{ch.Changes[0].RecordId}}); len(g.Records) != 0 {
		t.Fatal("opted-out record still readable")
	}

	// a wrong password stops the connection: one login, status error, no retry, until the user updates it
	if _, err := e.svc.UpdateConnection(e.user_, &integrationv1.UpdateConnectionRequest{WorkspaceId: e.ws, ConnectionId: c.Id, Values: map[string]string{"password": "other-password"}}); err != nil {
		t.Fatal(err)
	}
	logins := fake.logins.Load()
	e.tick()
	if fake.logins.Load() != logins+1 {
		t.Fatalf("logins: %d", fake.logins.Load()-logins)
	}
	list, _ := e.svc.ListConnections(e.user_, &integrationv1.ListConnectionsRequest{WorkspaceId: e.ws})
	if len(list.Connections) != 1 || list.Connections[0].Status != "error" || list.Connections[0].LastErrorReason != "auth_failed" {
		t.Fatalf("status: %+v", list.Connections)
	}
	// the owner (not a workspace member) is told once: names and the reason, no secret
	e.notifier.Wait()
	if got := e.courier.sent(); len(got) != 1 || got[0].EventType != "integration.provider_login_failed" || len(got[0].UserIDs) != 1 || got[0].UserIDs[0] != e.user ||
		got[0].Data["reason"] != "auth_failed" || got[0].Data["provider"] != "Fake EVN" || got[0].Data["link"] != "https://bill.example.com/integrations" {
		t.Fatalf("notification: %+v", got)
	} else {
		for k, v := range got[0].Data {
			if strings.Contains(v, password) || strings.Contains(v, "other-password") || k == "password" || k == "token" {
				t.Fatalf("secret in the notification: %s=%s", k, v)
			}
		}
	}
	for i := 0; i < 3; i++ {
		*e.clock = e.clock.Add(24 * time.Hour)
		e.tick()
	}
	if fake.logins.Load() != logins+1 {
		t.Fatal("auth_failed must not be retried (it would lock the account)")
	}
	e.notifier.Wait()
	if n := len(e.courier.sent()); n != 1 {
		t.Fatalf("a connection that stays in error must not notify again: %d", n)
	}
	if _, err := e.svc.SyncConnection(e.user_, &integrationv1.SyncConnectionRequest{WorkspaceId: e.ws, ConnectionId: c.Id}); reasonOf(err) != store.ReasonNeedsCredentials {
		t.Fatalf("sync of an errored connection: %v", err)
	}
	// the user fixes the password: back to active and synced at once
	if _, err := e.svc.UpdateConnection(e.user_, &integrationv1.UpdateConnectionRequest{WorkspaceId: e.ws, ConnectionId: c.Id, Values: map[string]string{"password": password}}); err != nil {
		t.Fatal(err)
	}
	e.tick()
	list, _ = e.svc.ListConnections(e.user_, &integrationv1.ListConnectionsRequest{WorkspaceId: e.ws})
	if list.Connections[0].Status != "active" || list.Connections[0].LastErrorReason != "" || list.Connections[0].LastOkAt == nil {
		t.Fatalf("after the fix: %+v", list.Connections[0])
	}
	e.notifier.Wait()
	if n := len(e.courier.sent()); n != 1 {
		t.Fatalf("fixing a connection sends nothing: %d", n)
	}
	// manual sync is rate limited
	if _, err := e.svc.SyncConnection(e.user_, &integrationv1.SyncConnectionRequest{WorkspaceId: e.ws, ConnectionId: c.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SyncConnection(e.user_, &integrationv1.SyncConnectionRequest{WorkspaceId: e.ws, ConnectionId: c.Id}); reasonOf(err) != store.ReasonSyncTooSoon {
		t.Fatalf("second sync: %v", err)
	}

	// somebody else's connection is not found
	other := authn.WithPrincipal(context.Background(), &authn.Principal{Subject: uuid.NewString(), ClientID: "web"})
	if _, err := e.svc.DeleteConnection(other, &integrationv1.DeleteConnectionRequest{WorkspaceId: e.ws, ConnectionId: c.Id}); reasonOf(err) != store.ReasonConnectionNotFound {
		t.Fatalf("delete by a stranger: %v", err)
	}

	// the password is nowhere: not in the logs, not in the audit, not in the stored columns (the blob is sealed)
	for _, ent := range e.logs.All() {
		b, _ := json.Marshal(append(ent.Context, ent.Context...))
		if strings.Contains(ent.Message+string(b), password) || strings.Contains(ent.Message+string(b), "other-password") || strings.Contains(string(b), "tok-abcdef") {
			t.Errorf("log leaks a secret: %s %s", ent.Message, b)
		}
	}
	var dump string
	if err := e.pool.QueryRow(context.Background(), `SELECT (SELECT coalesce(string_agg(action||detail, ' '), '') FROM integration_audit WHERE workspace_id=$1) ||
		(SELECT coalesce(string_agg(params::text||label||last_error_reason||consumer_settings::text, ' '), '') FROM integration_connections WHERE workspace_id=$1) ||
		(SELECT coalesce(string_agg(payload::text, ' '), '') FROM integration_records WHERE workspace_id=$1)`, e.ws).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dump, password) || strings.Contains(dump, "tok-abcdef") {
		t.Fatalf("a secret reached the database in clear: %s", dump)
	}
	var sealed []byte
	_ = e.pool.QueryRow(context.Background(), `SELECT credentials_sealed FROM integration_connections WHERE id=$1`, c.Id).Scan(&sealed)
	if len(sealed) == 0 || strings.Contains(string(sealed), password) {
		t.Fatal("credentials are not sealed")
	}

	// delete: the credentials, records and changes go
	if _, err := e.svc.DeleteConnection(e.user_, &integrationv1.DeleteConnectionRequest{WorkspaceId: e.ws, ConnectionId: c.Id}); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = e.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM integration_records WHERE connection_id=$1) + (SELECT count(*) FROM integration_changes WHERE connection_id=$1) + (SELECT count(*) FROM integration_sync_state WHERE connection_id=$1)`, c.Id).Scan(&n)
	if n != 0 {
		t.Fatalf("%d rows left after the delete", n)
	}
}

// A credential copied to another connection must not open (the connection is part of what is sealed).
func TestCredentialBoundToConnection(t *testing.T) {
	fake := newFakeEVN(t)
	e := newEnv(t, fake)
	if _, err := e.putProvider(fake, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AdminTestProvider(e.admin, &integrationv1.AdminTestProviderRequest{ProviderId: e.prov, Values: map[string]string{"username": "u", "password": password, "customerCode": "C1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.putProvider(fake, true); err != nil {
		t.Fatal(err)
	}
	mk := func() string {
		r, err := e.svc.CreateConnection(e.user_, &integrationv1.CreateConnectionRequest{WorkspaceId: e.ws, ProviderId: e.prov, Values: map[string]string{"username": "u", "password": password, "customerCode": "C"}})
		if err != nil {
			t.Fatal(err)
		}
		return r.Connection.Id
	}
	a, b := mk(), mk()
	if _, err := e.pool.Exec(context.Background(), `UPDATE integration_connections SET credentials_sealed=(SELECT credentials_sealed FROM integration_connections WHERE id=$1) WHERE id=$2`, a, b); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.LoadForSync(context.Background(), b); err == nil {
		t.Fatal("a sealed credential copied to another connection must not open")
	}
	if _, err := e.st.LoadForSync(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

// A worker only claims what it is asked to (a test sharing a database with a running service must not touch its
// connections), and a connection whose credentials a worker cannot open (a wrong key) is retried, not stopped.
func TestWorkerScopeAndWrongKey(t *testing.T) {
	fake := newFakeEVN(t)
	e := newEnv(t, fake)
	if _, err := e.putProvider(fake, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AdminTestProvider(e.admin, &integrationv1.AdminTestProviderRequest{ProviderId: e.prov, Values: map[string]string{"username": "u", "password": password, "customerCode": "C1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.putProvider(fake, true); err != nil {
		t.Fatal(err)
	}
	cc, err := e.svc.CreateConnection(e.user_, &integrationv1.CreateConnectionRequest{WorkspaceId: e.ws, ProviderId: e.prov, Values: map[string]string{"username": "u", "password": password, "customerCode": "C"}})
	if err != nil {
		t.Fatal(err)
	}
	status := func() (string, string) {
		var st, why string
		if err := e.pool.QueryRow(context.Background(), `SELECT status, last_error_reason FROM integration_connections WHERE id=$1`, cc.Connection.Id).Scan(&st, &why); err != nil {
			t.Fatal(err)
		}
		return st, why
	}
	engine := provider.New(true)
	engine.Now = func() time.Time { return *e.clock }
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	other, _ := sealer.New([]string{"zz:" + base64.StdEncoding.EncodeToString(key)})
	foreign := store.NewFromPool(e.pool, other)
	foreign.SetClock(func() time.Time { return *e.clock })
	deps := func(ws string) worker.Deps {
		return worker.Deps{Store: foreign, Engine: engine, Log: zap.NewNop(), Config: worker.Config{Lease: time.Minute, Batch: 50, Concurrency: 1, MaxFailuresPerDay: 12, WorkspaceID: ws}}
	}
	// another workspace: nothing of ours is claimed
	if err := worker.New(deps(uuid.NewString())).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st, why := status(); st != "active" || why != "" {
		t.Fatalf("a worker of another workspace touched the connection: %s %s", st, why)
	}
	// our workspace, wrong key: the failure is recorded, the connection stays active and is retried later
	if err := worker.New(deps(e.ws)).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st, why := status(); st != "active" || why != "credentials_unreadable" {
		t.Fatalf("wrong key: %s %s", st, why)
	}
	// the right key is back: it syncs by itself once the backoff is over
	*e.clock = e.clock.Add(24 * time.Hour)
	e.tick()
	if st, why := status(); st != "active" || why != "" {
		t.Fatalf("after the key came back: %s %s", st, why)
	}
}

// A change of a connection reaches the devices of its owner (and of nobody else) through the bus; the stream says ready first.
func TestRealtimeEvents(t *testing.T) {
	fake := newFakeEVN(t)
	e := newEnv(t, fake)
	bus, err := realtime.New(context.Background(), "redis://localhost:6379/0")
	if err != nil {
		t.Skip("no Redis: " + err.Error())
	}
	t.Cleanup(func() { _ = bus.Close() })
	e.svc = New(e.st, memberStub{}, provider.New(true), map[string]string{"billing-dev": "bill"}, WithBus(bus))
	if _, err := e.putProvider(fake, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AdminTestProvider(e.admin, &integrationv1.AdminTestProviderRequest{ProviderId: e.prov, Values: map[string]string{"username": "u", "password": password, "customerCode": "C1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.putProvider(fake, true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mine, err := realtime.Subscribe[live.Event](ctx, bus, live.Topic(e.ws, e.user))
	if err != nil {
		t.Fatal(err)
	}
	other, err := realtime.Subscribe[live.Event](ctx, bus, live.Topic(e.ws, uuid.NewString()))
	if err != nil {
		t.Fatal(err)
	}
	cc, err := e.svc.CreateConnection(e.user_, &integrationv1.CreateConnectionRequest{WorkspaceId: e.ws, ProviderId: e.prov, Values: map[string]string{"username": "u", "password": password, "customerCode": "C"}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-mine:
		if ev.Entity != live.EntityConnections {
			t.Fatalf("%+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("the owner heard nothing of the new connection")
	}
	// the worker tells the owner when a sync ends
	w := worker.New(worker.Deps{Store: e.st, Engine: provider.New(true), Bus: bus, Config: worker.Config{Lease: time.Minute, Batch: 10, Concurrency: 1, WorkspaceID: e.ws}})
	if err := w.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-mine:
		if ev.Entity != live.EntityConnections {
			t.Fatalf("%+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("the owner heard nothing of the sync")
	}
	select {
	case ev := <-other:
		t.Fatalf("another user heard %+v", ev)
	case <-time.After(300 * time.Millisecond):
	}
	_ = cc
}

// ---- a login that asks for a code ----

type fakeOTP struct {
	srv       *httptest.Server
	logins    atomic.Int32
	verifies  atomic.Int32
	sessionOK atomic.Bool // the provider takes the session token
}

func newFakeOTP(t *testing.T) *fakeOTP {
	f := &fakeOTP{}
	f.sessionOK.Store(true)
	mux := http.NewServeMux()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		f.logins.Add(1)
		_, _ = w.Write([]byte(`{"needOtp":true,"otpToken":"state-tok-777"}`))
	})
	mux.HandleFunc("/verify", func(w http.ResponseWriter, r *http.Request) {
		f.verifies.Add(1)
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b["token"] != "state-tok-777" || b["code"] != "123456" {
			http.Error(w, `{"e":"bad code"}`, 400)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"session-tok-999"}`))
	})
	mux.HandleFunc("/bills", func(w http.ResponseWriter, r *http.Request) {
		if !f.sessionOK.Load() || r.Header.Get("Authorization") != "Bearer session-tok-999" {
			http.Error(w, "no", 401)
			return
		}
		_, _ = w.Write([]byte(`[{"id":"B1","total":100,"due":"2026-03-01"},{"id":"B2","total":200,"due":"2026-04-01"}]`))
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOTP) spec() string {
	h := strings.TrimPrefix(f.srv.URL, "http://")
	return `{"allowedHosts":["` + h + `"],"fields":[{"key":"username"},{"key":"password","secret":true}],
	 "auth":[{"request":{"method":"POST","url":"http://` + h + `/login","json":{"username":"{{username}}","password":"{{password}}"}},
	   "challenge":"$.needOtp","state":{"otpToken":"$.otpToken"},
	   "resume":{"inputs":[{"key":"code","label":"Code"}],"request":{"method":"POST","url":"http://` + h + `/verify","json":{"token":"{{otpToken}}","code":"{{code}}"}},"extract":{"token":"$.access_token"}},
	   "extract":{"token":"$.access_token"}}],
	 "datasets":[{"id":"bills","kind":"invoice","every":"6h","steps":[{"request":{"url":"http://` + h + `/bills","headers":{"Authorization":"Bearer {{token}}"}},"list":"$[*]",
	   "map":{"externalKey":"$.id","name":"concat('Bill ',$.id)","amountMinor":"int($.total)","currency":"'VND'","dueOn":"date($.due)"}}]}]}`
}

func TestOTPResume(t *testing.T) {
	fake := newFakeOTP(t)
	e := newEnv(t, nil)
	ctx := context.Background()
	if _, err := e.svc.AdminPutProvider(e.admin, &integrationv1.AdminPutProviderRequest{ProviderId: e.prov, Name: "OTP provider", SpecJson: fake.spec()}); err != nil {
		t.Fatal(err)
	}
	// the test goes as far as the code and passes with a note: the provider can then be enabled
	tr, err := e.svc.AdminTestProvider(e.admin, &integrationv1.AdminTestProviderRequest{ProviderId: e.prov, Values: map[string]string{"username": "u", "password": password}})
	if err != nil || !tr.Ok || tr.ErrorReason != "challenge_reached" {
		t.Fatalf("test: %+v %v", tr, err)
	}
	if _, err := e.svc.AdminPutProvider(e.admin, &integrationv1.AdminPutProviderRequest{ProviderId: e.prov, Name: "OTP provider", Enabled: true, SpecJson: fake.spec()}); err != nil {
		t.Fatal(err)
	}
	cc, err := e.svc.CreateConnection(e.user_, &integrationv1.CreateConnectionRequest{WorkspaceId: e.ws, ProviderId: e.prov, Values: map[string]string{"username": "u", "password": password}})
	if err != nil {
		t.Fatal(err)
	}
	id := cc.Connection.Id
	conn := func() *integrationv1.Connection {
		l, err := e.svc.ListConnections(e.user_, &integrationv1.ListConnectionsRequest{WorkspaceId: e.ws})
		if err != nil || len(l.Connections) != 1 {
			t.Fatalf("%v %v", l, err)
		}
		return l.Connections[0]
	}
	resume := func(code string) *integrationv1.ResumeConnectionResponse {
		r, err := e.svc.ResumeConnection(e.user_, &integrationv1.ResumeConnectionRequest{WorkspaceId: e.ws, ConnectionId: id, Values: map[string]string{"code": code}})
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		return r
	}

	// the first run reaches the code: the connection waits for it and says what to type
	e.tick()
	c := conn()
	if c.Status != "action_required" || len(c.ChallengeInputs) != 1 || c.ChallengeInputs[0].Key != "code" || c.ChallengeExpiresAt == nil {
		t.Fatalf("waiting: %+v", c)
	}
	var sealed []byte
	_ = e.pool.QueryRow(ctx, `SELECT challenge_sealed FROM integration_connections WHERE id=$1`, id).Scan(&sealed)
	if len(sealed) == 0 || strings.Contains(string(sealed), "state-tok-777") {
		t.Fatal("the state of the challenge is not sealed")
	}

	// wrong codes are answers, not errors; the third drops the challenge
	for i := 0; i < store.MaxChallengeAttempts; i++ {
		if r := resume("000000"); r.Ok || r.ErrorReason != "challenge_failed" {
			t.Fatalf("wrong code %d: %+v", i, r)
		}
	}
	if _, err := e.svc.ResumeConnection(e.user_, &integrationv1.ResumeConnectionRequest{WorkspaceId: e.ws, ConnectionId: id, Values: map[string]string{"code": "123456"}}); reasonOf(err) != store.ReasonNoChallenge {
		t.Fatalf("after too many codes: %v", err)
	}
	if len(conn().ChallengeInputs) != 0 {
		t.Fatal("a dropped challenge must not be offered")
	}
	// syncing again makes the provider ask again; the right code then opens the connection
	*e.clock = e.clock.Add(time.Minute)
	if _, err := e.svc.SyncConnection(e.user_, &integrationv1.SyncConnectionRequest{WorkspaceId: e.ws, ConnectionId: id}); err != nil {
		t.Fatal(err)
	}
	e.tick()
	if c := conn(); c.Status != "action_required" || len(c.ChallengeInputs) != 1 {
		t.Fatalf("asked again: %+v", c)
	}
	r := resume("123456")
	if !r.Ok || r.Connection.Status != "active" || len(r.Connection.ChallengeInputs) != 0 {
		t.Fatalf("resume: %+v", r)
	}
	if b, _ := json.Marshal(r); strings.Contains(string(b), "123456") || strings.Contains(string(b), "session-tok") {
		t.Fatalf("the answer leaks: %s", b)
	}

	// the session is used: the datasets run without logging in again
	logins := fake.logins.Load()
	e.tick()
	if fake.logins.Load() != logins {
		t.Fatal("a connection with a session must not log in again")
	}
	recs, err := e.svc.ListRecords(e.user_, &integrationv1.ListRecordsRequest{WorkspaceId: e.ws, ConnectionId: id, Kind: "invoice"})
	if err != nil || len(recs.Records) != 2 {
		t.Fatalf("records: %v %v", recs, err)
	}

	// the provider stops taking the session: the worker logs in again, which asks for a code again
	fake.sessionOK.Store(false)
	*e.clock = e.clock.Add(7 * time.Hour)
	e.tick()
	if fake.logins.Load() != logins+1 || conn().Status != "action_required" {
		t.Fatalf("expired session: logins %d status %s", fake.logins.Load()-logins, conn().Status)
	}
	var kept int
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM integration_connections WHERE id=$1 AND session_sealed IS NOT NULL`, id).Scan(&kept)
	if kept != 0 {
		t.Fatal("a refused session must be forgotten")
	}
	// a new password drops what was kept for the old one
	fake.sessionOK.Store(true)
	if r := resume("123456"); !r.Ok {
		t.Fatalf("resume again: %+v", r)
	}
	if _, err := e.svc.UpdateConnection(e.user_, &integrationv1.UpdateConnectionRequest{WorkspaceId: e.ws, ConnectionId: id, Values: map[string]string{"password": "another-password"}}); err != nil {
		t.Fatal(err)
	}
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM integration_connections WHERE id=$1 AND session_sealed IS NOT NULL`, id).Scan(&kept)
	if kept != 0 {
		t.Fatal("the session of the old password must go")
	}
	// the password, the code and the tokens are in no log
	for _, ent := range e.logs.All() {
		b, _ := json.Marshal(ent.Context)
		for _, secret := range []string{password, "another-password", "123456", "000000", "state-tok-777", "session-tok-999"} {
			if strings.Contains(ent.Message+string(b), secret) {
				t.Errorf("log leaks %s: %s %s", secret, ent.Message, b)
			}
		}
	}
}

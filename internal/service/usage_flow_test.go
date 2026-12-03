package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/huponx/integration/internal/store"
	integrationv1 "github.com/huponx/protogen/go/integration/v1"
)

// A usage provider whose days are the first two of the current month (Ho Chi Minh) with 150 and 100 kWh.
func usageSpec(srv *httptest.Server) string {
	h := strings.TrimPrefix(srv.URL, "http://")
	return `{"allowedHosts":["` + h + `"],"fields":[{"key":"customerCode"}],
	 "datasets":[{"id":"daily","kind":"usage","every":"24h","combine":"sum","steps":[{"request":{"url":"http://` + h + `/usage?c={{customerCode}}"},
	   "list":"$[*]","map":{"meterId":"{{customerCode}}","granularity":"'day'","periodStart":"date($.day)","quantity":"$.kwh","unit":"'kWh'"}}]}]}`
}

func TestUsageAlertFlow(t *testing.T) {
	month := store.UsageMonth(time.Now())
	kwh := map[string]float64{month + "-01": 150, month + "-02": 100}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out []map[string]any
		for d, q := range kwh {
			out = append(out, map[string]any{"day": d, "kwh": q})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	e := newEnv(t, nil)
	spec := usageSpec(srv)
	if _, err := e.svc.AdminPutProvider(e.admin, &integrationv1.AdminPutProviderRequest{ProviderId: e.prov, Name: "Fake EVN", SpecJson: spec}); err != nil {
		t.Fatal(err)
	}
	if r, err := e.svc.AdminTestProvider(e.admin, &integrationv1.AdminTestProviderRequest{ProviderId: e.prov, Values: map[string]string{"customerCode": "C1"}}); err != nil || !r.Ok {
		t.Fatalf("test: %+v %v", r, err)
	}
	if _, err := e.svc.AdminPutProvider(e.admin, &integrationv1.AdminPutProviderRequest{ProviderId: e.prov, Name: "Fake EVN", Enabled: true, SpecJson: spec}); err != nil {
		t.Fatal(err)
	}
	cc, err := e.svc.CreateConnection(e.user_, &integrationv1.CreateConnectionRequest{WorkspaceId: e.ws, ProviderId: e.prov, Label: "home", Values: map[string]string{"customerCode": "C1"}})
	if err != nil {
		t.Fatal(err)
	}
	// what the EVN web app writes
	if _, err := e.pool.Exec(context.Background(), `UPDATE integration_connections SET consumer_settings=$2::jsonb WHERE id=$1`, cc.Connection.Id,
		`{"evn":{"tariff":{},"alerts":{"monthKwh":[200,300]}}}`); err != nil {
		t.Fatal(err)
	}
	sentUsage := func() []string {
		e.notifier.Wait()
		var keys []string
		for _, r := range e.courier.sent() {
			if r.EventType == "integration.usage_threshold" {
				keys = append(keys, r.IdempotencyKey)
			}
		}
		return keys
	}

	e.tick() // 250 kWh: 200 passed, 300 not
	got := sentUsage()
	if len(got) != 1 || got[0] != fmt.Sprintf("integration:usage:%s:%s:200", cc.Connection.Id, month) {
		t.Fatalf("first tick: %v", got)
	}
	for _, r := range e.courier.sent() {
		d := r.Data
		if r.UserIDs[0] != e.user || d["threshold"] != "200" || d["total"] != "250.0" || d["month"] != month || d["provider"] != "Fake EVN" || d["connection"] != "home" || d["link"] != "" { // the notifier of the test env has no usage origin
			t.Fatalf("notification: %+v", r)
		}
	}
	// the next sync tells nothing
	due := func() {
		if _, err := e.pool.Exec(context.Background(), `UPDATE integration_sync_state SET next_sync_at=now()-interval '1 minute', lease_until=NULL WHERE connection_id=$1`, cc.Connection.Id); err != nil {
			t.Fatal(err)
		}
	}
	due()
	e.tick()
	if got := sentUsage(); len(got) != 1 {
		t.Fatalf("second tick: %v", got)
	}
	// more consumption passes 300
	kwh[month+"-03"] = 80
	due()
	e.tick()
	if got := sentUsage(); len(got) != 2 || !strings.HasSuffix(got[1], ":300") {
		t.Fatalf("third tick: %v", got)
	}
}

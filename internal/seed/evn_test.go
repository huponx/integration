package seed

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/huponx/integration/internal/provider"
)

// history has the shape of the real answer of lichSuDienNangTieuThu: each row is a month and the same month a year before.
const history = `{"result":[
 {"THANG_HT":12,"NAM_HT":2025,"DIEN_TTHU_HT":173,"TONG_TIEN_HT":405475,"THANG_QK":12,"NAM_QK":2024,"DIEN_TTHU_QK":154,"TONG_TIEN_QK":340291},
 {"THANG_HT":1,"NAM_HT":2026,"DIEN_TTHU_HT":249,"TONG_TIEN_HT":633530,"THANG_QK":1,"NAM_QK":2025,"DIEN_TTHU_QK":259,"TONG_TIEN_QK":635353},
 {"THANG_HT":11,"NAM_HT":2026,"DIEN_TTHU_HT":161,"TONG_TIEN_HT":356107,"THANG_QK":11,"NAM_QK":2025,"DIEN_TTHU_QK":170,"TONG_TIEN_QK":397764}
]}`

func TestEVNMonthlyHistory(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/cskh/user/login":
			_, _ = w.Write([]byte(`{"access_token":"tok-evn","isShowCaptcha":false}`))
		case "/api/remote/customers/infos":
			_, _ = w.Write([]byte(`{"customerCodes":[{"customerCode":"PC03AA0257351","orgCode":"PC03"}]}`))
		case "/api/remote/lichSuDienNangTieuThu":
			asked = append(asked, r.URL.Query().Get("customerCode")+" "+r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(history))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	raw := strings.NewReplacer("https://cskh-api.cpc.vn", srv.URL, "cskh-api.cpc.vn", strings.TrimPrefix(srv.URL, "http://")).Replace(EVNCPC)
	spec, err := provider.ParseSpec([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	e := provider.New(true)
	e.Now = func() time.Time { return time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC) }
	s := provider.NewSession(spec, map[string]string{"username": "u", "password": "pw-1234"})
	if err := e.Authenticate(context.Background(), spec, s); err != nil {
		t.Fatal(err)
	}
	d, ok := spec.Dataset("monthly")
	if !ok {
		t.Fatal("no dataset monthly")
	}
	res, err := e.RunDataset(context.Background(), spec, d, s, e.RangeFor(d, e.Now()))
	if err != nil {
		t.Fatal(err)
	}
	// each row gives its month and the same month of the year before: 6 months, none twice
	if len(res.Records) != 6 {
		t.Fatalf("%d records: %+v", len(res.Records), res.Records)
	}
	got := map[string]float64{}
	for _, r := range res.Records {
		p := r.Payload
		if p["granularity"] != "month" || p["unit"] != "kWh" || p["meterId"] != "PC03AA0257351" {
			t.Errorf("record: %+v", p)
		}
		q, _ := p["quantity"].(float64)
		got[p["periodStart"].(string)] = q
	}
	want := map[string]float64{"2025-12-01": 173, "2024-12-01": 154, "2026-01-01": 249, "2025-01-01": 259, "2026-11-01": 161, "2025-11-01": 170}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v (got %v)", k, got[k], v, got)
		}
	}
	if len(asked) != 2 || asked[0] != "PC03AA0257351 Bearer tok-evn" {
		t.Errorf("history requests: %v", asked)
	}
}

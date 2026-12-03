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

// invoices has the shape of the real answer (an unpaid invoice of this month, a paid one with lines).
const invoices = `{"status":200,"data":[
 {"id":75917,"code":"PT075917","amount":495825.0,"paidAmount":0.0,"receiptDate":"2026-11-27T09:11:42.753","targetMonth":11,"targetYear":2026,
  "isPayment":false,"periodFromDate":"2026-11-01T00:00:00","periodToDate":"2026-11-30T00:00:00","listDetail":[],"createdDate":"2026-11-27T09:11:42.753","isDeleted":false},
 {"id":74694,"code":"PT074694","amount":516825.0,"paidAmount":516825.0,"receiptDate":"2026-11-02T00:00:00","targetMonth":10,"targetYear":2026,
  "isPayment":true,"periodFromDate":"2026-10-01T00:00:00","periodToDate":"2026-10-31T00:00:00","createdDate":"2026-10-27T10:05:48.027","isDeleted":false,
  "listDetail":[{"priceName":"Service","price":16825,"quantity":1},{"priceName":"Parking","price":500000,"quantity":1}]}
,
 {"id":35847,"code":"PT035847","amount":215550.0,"receiptDate":"2023-04-20T14:47:47.587","targetMonth":1,"targetYear":2021,"isPayment":true,
  "periodFromDate":"2021-01-01T00:00:00","periodToDate":"2021-01-31T00:00:00","createdDate":"2023-04-20T14:47:47.587","isDeleted":false},
 {"id":35000,"code":"PT035000","amount":100000.0,"receiptDate":"2020-02-20T14:47:47.587","targetMonth":2,"targetYear":2020,"isPayment":false,
  "periodFromDate":"2020-02-01T00:00:00","periodToDate":"2020-02-29T00:00:00","createdDate":"2020-02-20T14:47:47.587","isDeleted":false},
 {"id":76000,"code":"PT076000","amount":100000.0,"receiptDate":"2026-11-20T14:47:47.587","targetMonth":11,"targetYear":2026,"isPayment":false,
  "periodFromDate":"2026-11-01T00:00:00","periodToDate":"2026-11-30T00:00:00","createdDate":"2026-11-20T14:47:47.587","isDeleted":true}
],"message":"OK","error":null}`

// details are the answers of GetDetail (personal data left out): the lines add up to the amount of the invoice.
var details = map[string]string{
	"75917": `{"status":200,"data":{"id":75917,"listDetail":[
	 {"priceName":"Phí QLCC","price":4500,"quantity":71.85,"finalTotal":323325},
	 {"priceName":"Giữ xe","price":120000,"quantity":1,"finalTotal":120000},
	 {"priceName":"Tiền nước","price":52500,"quantity":1,"finalTotal":52500}]}}`,
	"74694": `{"status":200,"data":{"id":74694,"listDetail":[{"priceName":"Service","price":16825,"quantity":1,"finalTotal":16825}]}}`,
}

func TestNozzaSpecRuns(t *testing.T) {
	var auth string
	var asked []string
	fail := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/login":
			w.Write([]byte(`{"status":200,"data":{"accessToken":"tok-abc","userId":28330,"tokenType":"Bearer"}}`))
		case "/api/ProductInvoice/GetInvoices/28330":
			auth = r.Header.Get("Authorization")
			w.Write([]byte(invoices))
		default:
			id, ok := strings.CutPrefix(r.URL.Path, "/api/ProductInvoice/GetDetail/")
			if !ok {
				http.NotFound(w, r)
				return
			}
			asked = append(asked, id)
			if id == fail {
				http.Error(w, "boom", 500)
				return
			}
			w.Write([]byte(details[id]))
		}
	}))
	defer srv.Close()
	raw := strings.NewReplacer("serviceclient.niceoffice.vn", strings.TrimPrefix(srv.URL, "http://")).Replace(Nozza)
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
	d, _ := spec.Dataset("bills")
	res, err := e.RunDataset(context.Background(), spec, d, s, e.RangeFor(d, e.Now()))
	if err != nil {
		t.Fatal(err)
	}
	// kept: the unpaid and the recent paid invoice, and the unpaid one of 2020 (an unpaid invoice is always followed);
	// dropped: the paid invoice of 2021 (outside the window) and the deleted one
	if auth != "Bearer tok-abc" || len(res.Records) != 3 || res.Dropped != 2 {
		t.Fatalf("auth %q, %d records, %d dropped", auth, len(res.Records), res.Dropped)
	}
	for _, r := range res.Records {
		if r.ExternalKey == "PT035847" || r.ExternalKey == "PT076000" {
			t.Errorf("%s should have been dropped", r.ExternalKey)
		}
	}
	due := res.Records[0].Payload
	if res.Records[0].ExternalKey != "PT075917" || due["amountMinor"] != int64(495825) || due["paid"] != false || due["dueOn"] != "2026-11-30" || due["issuedOn"] != "2026-11-27" || due["name"] != "Nozza 11/2026" {
		t.Errorf("unpaid invoice: %+v", due)
	}
	paid := res.Records[1].Payload
	if paid["paid"] != true || paid["paidOn"] != "2026-11-02" {
		t.Errorf("paid invoice: %+v", paid)
	}
	items, _ := due["items"].([]map[string]any)
	if len(items) != 3 || items[0]["name"] != "Phí QLCC (71.85 × 4500)" || items[0]["unitAmountMinor"] != int64(323325) || items[2]["name"] != "Tiền nước (1 × 52500)" {
		t.Errorf("items: %+v", due["items"])
	}
	// only the invoices that are kept cost a request (the dropped ones and the unpaid one of 2020 have no detail here)
	if strings.Join(asked, ",") != "75917,74694,35000" {
		t.Errorf("detail requests: %v", asked)
	}
}

// A detail answer that fails costs the invoice its lines, not the invoice nor the run.
func TestNozzaDetailFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/auth/login":
			w.Write([]byte(`{"status":200,"data":{"accessToken":"tok-abc","userId":28330}}`))
		case r.URL.Path == "/api/ProductInvoice/GetInvoices/28330":
			w.Write([]byte(invoices))
		case r.URL.Path == "/api/ProductInvoice/GetDetail/75917":
			http.Error(w, "boom tok-abc", 500)
		default:
			w.Write([]byte(details["74694"]))
		}
	}))
	defer srv.Close()
	raw := strings.NewReplacer("serviceclient.niceoffice.vn", strings.TrimPrefix(srv.URL, "http://")).Replace(Nozza)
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
	d, _ := spec.Dataset("bills")
	res, err := e.RunDataset(context.Background(), spec, d, s, e.RangeFor(d, e.Now()))
	if err != nil || len(res.Records) != 3 {
		t.Fatalf("%v, %d records", err, len(res.Records))
	}
	if items, _ := res.Records[0].Payload["items"].([]map[string]any); len(items) != 0 {
		t.Errorf("items of the failed invoice: %+v", items)
	}
	for _, ts := range s.Trace {
		if strings.Contains(ts.Note, "tok-abc") {
			t.Errorf("trace leaks the token: %+v", ts)
		}
	}
}

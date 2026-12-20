package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestExpr(t *testing.T) {
	doc := map[string]any{"id": json.Number("7"), "ngay": "2026-03-18T00:00:00", "total": "1.234.000", "m": json.Number("3")}
	vars := map[string]any{"item": map[string]any{"customerCode": "PC01"}}
	cases := map[string]any{
		"'VND'":                               "VND",
		"$.id":                                json.Number("7"),
		"$.data.x || $.id":                    json.Number("7"),
		"date($.ngay, '2006-01-02T15:04:05')": "2026-03-18",
		"int($.total)":                        int64(1234000),
		"concat({{item.customerCode}},'-',pad($.m,2))": "PC01-03",
		"upper('a')":                "A",
		"not($.id)":                 false,
		"not($.missing)":            true,
		"addDays('2026-11-30', 10)": "2026-12-10",
		"addMonths(concat('2026-','11','-01'), 1)": "2026-12-01",
	}
	for e, want := range cases {
		got, err := EvalExpr(e, doc, vars)
		if err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", e, got, err, want)
		}
	}
	for _, e := range []string{"", "nofunc(1)", "$x", "concat(", "{{a"} {
		if CheckExpr(e) == nil {
			t.Errorf("%q must not parse", e)
		}
	}
}

func TestSelectFallback(t *testing.T) {
	var a, b any
	json.Unmarshal([]byte(`{"data":[1,2]}`), &a)
	json.Unmarshal([]byte(`[3]`), &b)
	for i, c := range []struct {
		doc any
		n   int
	}{{a, 2}, {b, 1}} {
		got, _ := Select(c.doc, "$.data[*] || $[*]")
		if len(got) != c.n {
			t.Errorf("%d: %v", i, got)
		}
	}
}

func specFor(host string) string {
	return `{
 "allowedHosts":["` + host + `"],
 "fields":[{"key":"username"},{"key":"password","secret":true},{"key":"code"}],
 "auth":[{"request":{"method":"POST","url":"http://` + host + `/login","json":{"user":"{{username}}","pass":"{{password}}"}},
          "extract":{"token":"$.token"},"challenge":"$.captcha"}],
 "datasets":[
  {"id":"bills","kind":"invoice","every":"6h","steps":[
    {"request":{"url":"http://` + host + `/customers","headers":{"Authorization":"Bearer {{token}}"}},"save":{}},
    {"foreach":"$.customers[*] || $[*]","request":{"url":"http://` + host + `/c/{{item.code}}/bills","headers":{"Authorization":"Bearer {{token}}"}},
     "list":"$[*] || $.data[*]","map":{"externalKey":"concat({{item.code}},'-',$.year,'-',$.month)","name":"concat($.month,'/',$.year)",
       "period":"concat($.year,'-',pad($.month,2))","amountMinor":"int($.totalAmount)","currency":"'VND'"}}]},
  {"id":"daily","kind":"usage","every":"24h","window":{"backfillDays":10},"combine":"sum","steps":[
    {"request":{"url":"http://` + host + `/customers","headers":{"Authorization":"Bearer {{token}}"}},"save":{}},
    {"foreach":"$.customers[*]","optional":true,"request":{"url":"http://` + host + `/usage?c={{item.code}}&from={{from}}","headers":{"Authorization":"Bearer {{token}}"}},
     "list":"$[*]","map":{"meterId":"{{item.code}}","granularity":"'day'","periodStart":"date($.ngay)","quantity":"$.kwh","unit":"'kWh'"}}]}
 ]}`
}

func fakeProvider(t *testing.T) (*httptest.Server, *[]string) {
	var log []string
	mux := http.NewServeMux()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		if b["pass"] != "secret-pw" {
			http.Error(w, `{"error":"bad"}`, 401)
			return
		}
		w.Write([]byte(`{"token":"tok-123456"}`))
	})
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			log = append(log, r.URL.String())
			if r.Header.Get("Authorization") != "Bearer tok-123456" {
				http.Error(w, "no", 403)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/customers", auth(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"customers":[{"code":"A1"},{"code":"B2"}]}`))
	}))
	mux.HandleFunc("/c/A1/bills", auth(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"year":2026,"month":3,"totalAmount":"150000"},{"year":2026,"month":2,"totalAmount":99000.0}]`))
	}))
	mux.HandleFunc("/c/B2/bills", auth(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"year":2026,"month":3,"totalAmount":1}]}`))
	}))
	mux.HandleFunc("/usage", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("c") == "B2" {
			http.Error(w, "boom", 500)
			return
		}
		w.Write([]byte(`[{"ngay":"2026-03-18T00:00:00","kwh":2.5},{"ngay":"2026-03-18T00:00:00","kwh":1}]`))
	}))
	return httptest.NewServer(mux), &log
}

func testEngine() *Engine {
	e := New(true)
	e.Now = func() time.Time { return time.Date(2026, 3, 20, 10, 0, 0, 0, time.UTC) }
	return e
}

func TestRunEndToEnd(t *testing.T) {
	srv, _ := fakeProvider(t)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	spec, err := ParseSpec([]byte(specFor(host)))
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine()
	s := NewSession(spec, map[string]string{"username": "u", "password": "secret-pw"})
	if err := e.Authenticate(context.Background(), spec, s); err != nil {
		t.Fatal(err)
	}
	bills, _ := spec.Dataset("bills")
	res, err := e.RunDataset(context.Background(), spec, bills, s, e.RangeFor(bills, time.Time{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Records) != 3 || res.Records[0].ExternalKey != "A1-2026-3" || res.Records[0].Payload["amountMinor"] != int64(150000) || res.Records[0].Payload["issuedOn"] != "2026-03-01" {
		t.Fatalf("%+v", res.Records)
	}
	// the optional step of B2 fails with a 500 and the run still returns the other customer, summed by day
	daily, _ := spec.Dataset("daily")
	res, err = e.RunDataset(context.Background(), spec, daily, s, e.RangeFor(daily, time.Time{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Records) != 1 || res.Records[0].Payload["quantity"] != 3.5 {
		t.Fatalf("%+v", res.Records)
	}
	// the trace holds hosts and statuses, nothing of the values
	b, _ := json.Marshal(s.Trace)
	for _, secret := range []string{"secret-pw", "tok-123456", "A1"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("trace leaks %s: %s", secret, b)
		}
	}
}

func TestWindow(t *testing.T) {
	e := testEngine()
	d := Dataset{Window: &Window{BackfillDays: 90}}
	if r := e.RangeFor(d, time.Time{}); r.From.Format("2006-01-02") != "2025-12-20" || r.To.Format("2006-01-02") != "2026-03-20" {
		t.Fatalf("%v", r)
	}
	if r := e.RangeFor(d, time.Date(2026, 3, 19, 0, 0, 0, 0, time.UTC)); r.From.Format("2006-01-02") != "2026-03-12" {
		t.Fatalf("%v", r)
	}
}

func TestAuthFailedAndChallenge(t *testing.T) {
	srv, _ := fakeProvider(t)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	spec, _ := ParseSpec([]byte(specFor(host)))
	e := testEngine()
	s := NewSession(spec, map[string]string{"username": "u", "password": "wrong-pw"})
	err := e.Authenticate(context.Background(), spec, s)
	if ee, ok := err.(*Error); !ok || ee.Reason != ReasonAuthFailed || ee.Retryable() {
		t.Fatalf("%v", err)
	}
	cap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"token":"abcdef","captcha":true}`)) }))
	defer cap.Close()
	spec2, _ := ParseSpec([]byte(specFor(strings.TrimPrefix(cap.URL, "http://"))))
	err = e.Authenticate(context.Background(), spec2, NewSession(spec2, map[string]string{"username": "u", "password": "pw-1234"}))
	if ee, ok := err.(*Error); !ok || ee.Reason != ReasonActionRequired {
		t.Fatalf("%v", err)
	}
}

func TestHostAllowlistAndRedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"token":"x"}`)) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
	}))
	defer srv.Close()
	spec, err := ParseSpec([]byte(specFor(strings.TrimPrefix(srv.URL, "http://"))))
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine()
	// login is a POST: a redirect is not followed at all; a GET redirect off the allowlist is refused
	err = e.Authenticate(context.Background(), spec, NewSession(spec, map[string]string{"username": "u", "password": "pw-1234"}))
	if err == nil {
		t.Fatal("redirect must fail")
	}
	s := NewSession(spec, nil)
	_, _, err = e.do(context.Background(), spec, s, Request{URL: "http://" + strings.TrimPrefix(srv.URL, "http://") + "/x"}, "t")
	if ee, ok := err.(*Error); !ok || ee.Reason != ReasonHostNotAllowed {
		t.Fatalf("%v", err)
	}
}

func TestSpecValidation(t *testing.T) {
	bad := map[string]string{
		"host not allowed": `{"allowedHosts":["a.com"],"datasets":[{"id":"d","kind":"usage","every":"1h","steps":[{"request":{"url":"https://evil.com/x"},"list":"$[*]","map":{"meterId":"'a'","granularity":"'day'","periodStart":"$.d","quantity":"$.q","unit":"'kWh'"}}]}]}`,
		"templated host":   `{"allowedHosts":["a.com"],"fields":[{"key":"h"}],"datasets":[{"id":"d","kind":"usage","every":"1h","steps":[{"request":{"url":"https://{{h}}/x"},"list":"$[*]","map":{}}]}]}`,
		"unknown kind":     `{"allowedHosts":["a.com"],"datasets":[{"id":"d","kind":"nope","every":"1h","steps":[]}]}`,
		"every too small":  `{"allowedHosts":["a.com"],"datasets":[{"id":"d","kind":"usage","every":"1s","steps":[]}]}`,
		"every under 15m":  `{"allowedHosts":["a.com"],"datasets":[{"id":"d","kind":"usage","every":"10m","steps":[]}]}`,
		"missing field":    `{"allowedHosts":["a.com"],"datasets":[{"id":"d","kind":"usage","every":"1h","steps":[{"request":{"url":"https://a.com/x"},"list":"$[*]","map":{"meterId":"'a'"}}]}]}`,
		"bad expr":         `{"allowedHosts":["a.com"],"datasets":[{"id":"d","kind":"usage","every":"1h","steps":[{"request":{"url":"https://a.com/x"},"list":"$[*]","map":{"meterId":"eval(1)","granularity":"'day'","periodStart":"$.d","quantity":"$.q","unit":"'kWh'"}}]}]}`,
		"unknown key":      `{"allowedHosts":["a.com"],"script":"x","datasets":[]}`,
	}
	for name, s := range bad {
		if _, err := ParseSpec([]byte(s)); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

func TestLimits(t *testing.T) {
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"a":"` + strings.Repeat("x", 2000) + `"}`))
	}))
	defer big.Close()
	host := strings.TrimPrefix(big.URL, "http://")
	spec, _ := ParseSpec([]byte(specFor(host)))
	e := testEngine()
	e.Limits.MaxBody = 100
	_, _, err := e.do(context.Background(), spec, NewSession(spec, nil), Request{URL: big.URL + "/"}, "t")
	if ee, ok := err.(*Error); !ok || ee.Reason != ReasonTooLarge {
		t.Fatalf("%v", err)
	}
	e = testEngine()
	e.Limits.MaxRequests = 1
	s := NewSession(spec, nil)
	e.do(context.Background(), spec, s, Request{URL: big.URL + "/"}, "t")
	if _, _, err := e.do(context.Background(), spec, s, Request{URL: big.URL + "/"}, "t"); err == nil || !strings.Contains(err.Error(), ReasonLimit) {
		t.Fatalf("%v", err)
	}
	_ = url.QueryEscape
}

func TestDateFilterInTemplates(t *testing.T) {
	vars := map[string]any{"from": "2026-03-02", "to": "2026-12-03"}
	got, err := renderURL("https://h/x?fromDate={{from|02-01-2006}}%2000%3A00%3A00&to={{ to | 02-01-2006 }}", vars)
	if err != nil || got != "https://h/x?fromDate=02-03-2026%2000%3A00%3A00&to=03-12-2026" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := renderURL("https://h/{{nope|02-01-2006}}", vars); err == nil {
		t.Fatal("unknown variable")
	}
}

func TestInvoiceItems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"Id":"I1","Month":"03","Total":300,"ListDetail":[{"PriceName":"Day","Price":100,"Quantity":2},{"PriceName":"Night","Price":"100","Quantity":1}]},{"Id":"I2","Month":"04","Total":50,"ListDetail":[]}]`))
	}))
	defer srv.Close()
	h := strings.TrimPrefix(srv.URL, "http://")
	raw := `{"allowedHosts":["` + h + `"],"datasets":[{"id":"i","kind":"invoice","every":"6h","steps":[{"request":{"url":"http://` + h + `/x"},"list":"$[*]",
	 "map":{"externalKey":"$.Id","name":"concat('Invoice ',$.Month)","period":"concat('2026-',$.Month)","amountMinor":"int($.Total)","currency":"'VND'"},
	 "items":{"list":"$.ListDetail[*]","map":{"name":"$.PriceName","unitAmountMinor":"int($.Price)","quantity":"int($.Quantity)"}}}]}]}`
	spec, err := ParseSpec([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine()
	s := NewSession(spec, nil)
	d, _ := spec.Dataset("i")
	res, err := e.RunDataset(context.Background(), spec, d, s, e.RangeFor(d, time.Time{}))
	if err != nil || len(res.Records) != 2 {
		t.Fatalf("%v %+v", err, res)
	}
	items, _ := res.Records[0].Payload["items"].([]map[string]any)
	if len(items) != 2 || items[0]["name"] != "Day" || items[0]["unitAmountMinor"] != int64(100) || items[0]["quantity"] != int64(2) || items[1]["unitAmountMinor"] != int64(100) {
		t.Fatalf("items: %#v", res.Records[0].Payload["items"])
	}
	if _, has := res.Records[1].Payload["items"]; has {
		t.Fatal("an invoice without lines must not carry an empty items")
	}
	for name, mod := range map[string]func(string) string{
		"items on a usage kind": func(s string) string { return strings.Replace(s, `"kind":"invoice"`, `"kind":"usage"`, 1) },
		"unknown item field":    func(s string) string { return strings.Replace(s, `"quantity":"int($.Quantity)"`, `"colour":"'x'"`, 1) },
		"missing name":          func(s string) string { return strings.Replace(s, `"name":"$.PriceName",`, ``, 1) },
		"bad item expression":   func(s string) string { return strings.Replace(s, `int($.Price)`, `nope($.Price)`, 1) },
		"items and map.items": func(s string) string {
			return strings.Replace(s, `"currency":"'VND'"`, `"currency":"'VND'","items":"$.x"`, 1)
		},
	} {
		if _, err := ParseSpec([]byte(mod(raw))); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

func TestInvoiceItemsRequest(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x":
			_, _ = w.Write([]byte(`[{"Id":"I1","Total":300},{"Id":"I2","Total":50},{"Id":"I3","Total":70}]`))
		case "/d/I2":
			asked = append(asked, "I2")
			http.Error(w, "boom", 500)
		default:
			asked = append(asked, strings.TrimPrefix(r.URL.Path, "/d/"))
			_, _ = w.Write([]byte(`{"lines":[{"n":"Day","t":300}]}`))
		}
	}))
	defer srv.Close()
	h := strings.TrimPrefix(srv.URL, "http://")
	raw := `{"allowedHosts":["` + h + `"],"datasets":[{"id":"i","kind":"invoice","every":"6h","steps":[{"request":{"url":"http://` + h + `/x"},"list":"$[*]",
	 "where":"not(gte($.Total, 60)) ",
	 "map":{"externalKey":"$.Id","name":"'Invoice'","period":"'2026-03'","amountMinor":"int($.Total)","currency":"'VND'"},
	 "items":{"request":{"url":"http://` + h + `/d/{{item.Id}}"},"list":"$.lines[*]","map":{"name":"$.n","unitAmountMinor":"int($.t)"}}}]}]}`
	spec, err := ParseSpec([]byte(strings.Replace(raw, `"where":"not(gte($.Total, 60)) ",`, "", 1)))
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine()
	s := NewSession(spec, nil)
	d, _ := spec.Dataset("i")
	res, err := e.RunDataset(context.Background(), spec, d, s, e.RangeFor(d, time.Time{}))
	if err != nil || len(res.Records) != 3 {
		t.Fatalf("%v %+v", err, res)
	}
	if items, _ := res.Records[0].Payload["items"].([]map[string]any); len(items) != 1 || items[0]["name"] != "Day" || items[0]["unitAmountMinor"] != int64(300) {
		t.Fatalf("items: %#v", res.Records[0].Payload["items"])
	}
	// a detail that fails costs the invoice its lines only
	if _, has := res.Records[1].Payload["items"]; has || res.Records[2].Payload["items"] == nil {
		t.Fatalf("items of I2 %v, I3 %v", res.Records[1].Payload["items"], res.Records[2].Payload["items"])
	}
	// an invoice dropped by where costs no request
	withWhere := strings.Replace(raw, `"where":"not(gte($.Total, 60)) ",`, `"where":"gte($.Total, 60)",`, 1)
	asked = nil
	spec, err = ParseSpec([]byte(withWhere))
	if err != nil {
		t.Fatal(err)
	}
	d, _ = spec.Dataset("i")
	res, err = e.RunDataset(context.Background(), spec, d, NewSession(spec, nil), e.RangeFor(d, time.Time{}))
	if err != nil || len(res.Records) != 2 || strings.Join(asked, ",") != "I1,I3" {
		t.Fatalf("%v records %d asked %v", err, len(res.Records), asked)
	}
	// the host of the request must be allowed
	bad := strings.Replace(raw, `"url":"http://`+h+`/d/{{item.Id}}"`, `"url":"http://evil.example/d/{{item.Id}}"`, 1)
	if _, err := ParseSpec([]byte(bad)); err == nil {
		t.Error("a host outside allowedHosts must be rejected")
	}
}

// otpSpec is a login that asks for a code the first time: /login answers needOtp and a token for the second half, and
// /verify turns that token and the code of the user into the session.
func otpSpec(h string) string {
	return `{"allowedHosts":["` + h + `"],"fields":[{"key":"username"},{"key":"password","secret":true}],
	 "auth":[{"request":{"method":"POST","url":"http://` + h + `/login","json":{"username":"{{username}}","password":"{{password}}"}},
	   "challenge":"$.needOtp","state":{"otpToken":"$.otpToken"},
	   "resume":{"inputs":[{"key":"code","label":"Code"}],"request":{"method":"POST","url":"http://` + h + `/verify","json":{"token":"{{otpToken}}","code":"{{code}}"}},"extract":{"token":"$.access_token"}},
	   "extract":{"token":"$.access_token"}}],
	 "datasets":[{"id":"bills","kind":"invoice","every":"6h","steps":[{"request":{"url":"http://` + h + `/bills","headers":{"Authorization":"Bearer {{token}}"}},"list":"$[*]",
	   "map":{"externalKey":"$.id","name":"'Bill'","amountMinor":"int($.total)","currency":"'VND'","dueOn":"date($.due)"}}]}]}`
}

func otpProvider() *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"needOtp":true,"otpToken":"state-tok-777"}`))
	})
	mux.HandleFunc("/verify", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b["token"] != "state-tok-777" || b["code"] != "123456" {
			http.Error(w, `{"e":"bad code"}`, 400)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"session-tok-999"}`))
	})
	mux.HandleFunc("/bills", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer session-tok-999" {
			http.Error(w, "no", 401)
			return
		}
		_, _ = w.Write([]byte(`[{"id":"B1","total":100,"due":"2026-03-01"}]`))
	})
	return httptest.NewServer(mux)
}

func TestChallengeAndResume(t *testing.T) {
	srv := otpProvider()
	defer srv.Close()
	spec, err := ParseSpec([]byte(otpSpec(strings.TrimPrefix(srv.URL, "http://"))))
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine()
	s := NewSession(spec, map[string]string{"username": "u", "password": "pw-1234"})
	err = e.Authenticate(context.Background(), spec, s)
	pe, ok := err.(*Error)
	if !ok || pe.Reason != ReasonActionRequired || pe.Challenge == nil || pe.Challenge.Step != 0 || pe.Challenge.State["otpToken"] != "state-tok-777" || len(pe.Challenge.Inputs) != 1 {
		t.Fatalf("challenge: %#v", err)
	}
	// the state is masked in everything the session shows
	if got := s.Mask("x state-tok-777 y"); strings.Contains(got, "state-tok-777") {
		t.Fatal("the state of the challenge is not masked")
	}
	// the user types the code later, in another session: a wrong one is refused, the right one gives the session
	s2 := NewSession(spec, map[string]string{"username": "u", "password": "pw-1234"})
	err = e.Resume(context.Background(), spec, s2, 0, pe.Challenge.State, map[string]string{"code": "000000"})
	if pe2, ok := err.(*Error); !ok || pe2.Reason != ReasonChallengeFailed || pe2.Retryable() {
		t.Fatalf("wrong code: %#v", err)
	}
	s3 := NewSession(spec, map[string]string{"username": "u", "password": "pw-1234"})
	if err := e.Resume(context.Background(), spec, s3, 0, pe.Challenge.State, map[string]string{"code": "123456"}); err != nil {
		t.Fatal(err)
	}
	if got := s3.Exported(); got["token"] != "session-tok-999" || len(got) != 1 {
		t.Fatalf("exported: %v", got)
	}
	// a restored session runs the datasets without logging in; the code and the token are in no trace
	s4 := NewSession(spec, map[string]string{"username": "u", "password": "pw-1234"})
	s4.Restore(s3.Exported())
	d, _ := spec.Dataset("bills")
	res, err := e.RunDataset(context.Background(), spec, d, s4, e.RangeFor(d, time.Time{}))
	if err != nil || len(res.Records) != 1 {
		t.Fatalf("%v %+v", err, res)
	}
	b, _ := json.Marshal(append(append(s2.Trace, s3.Trace...), s4.Trace...))
	for _, secret := range []string{"123456", "000000", "session-tok-999", "state-tok-777"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("trace leaks %s", secret)
		}
	}
	// a required input that is empty never reaches the provider
	if err := e.Resume(context.Background(), spec, NewSession(spec, nil), 0, pe.Challenge.State, map[string]string{"code": "  "}); err == nil {
		t.Fatal("an empty code must be refused")
	}
}

func TestResumeSpecValidation(t *testing.T) {
	good := otpSpec("a.com")
	if _, err := ParseSpec([]byte(good)); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(string) string{
		"resume without challenge": func(s string) string { return strings.Replace(s, `"challenge":"$.needOtp",`, ``, 1) },
		"no inputs": func(s string) string {
			return strings.Replace(s, `"inputs":[{"key":"code","label":"Code"}]`, `"inputs":[]`, 1)
		},
		"input clashes with field": func(s string) string { return strings.Replace(s, `"key":"code"`, `"key":"password"`, 1) },
		"resume host not allowed":  func(s string) string { return strings.Replace(s, `http://a.com/verify`, `http://evil.com/verify`, 1) },
		"state name reserved":      func(s string) string { return strings.Replace(s, `"otpToken":"$.otpToken"`, `"item":"$.otpToken"`, 1) },
	} {
		if _, err := ParseSpec([]byte(mod(good))); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

func TestInsecureHostsAreTheOnlyHostsThatMayUseHttp(t *testing.T) {
	spec := func(extra string) string {
		return `{"allowedHosts":["nozza.example"]` + extra + `,"fields":[],"auth":[{"request":{"method":"POST","url":"http://nozza.example/login","json":{}},"extract":{"token":"$.token"}}],"datasets":[{"id":"b","kind":"invoice","every":"6h","steps":[{"request":{"url":"http://nozza.example/x"},"list":"$[*]","map":{"externalKey":"$.id","name":"$.id","amountMinor":"$.a","currency":"'VND'","dueOn":"$.d"}}]}]}`
	}
	// a strict engine (as in production): http is refused unless the host is named in insecureHosts
	e := New(false)
	run := func(raw string) error {
		s, err := ParseSpec([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return e.Authenticate(context.Background(), s, NewSession(s, nil))
	}
	if err := run(spec("")); err == nil || err.(*Error).Reason != ReasonHostNotAllowed {
		t.Fatalf("http without insecureHosts: %v", err)
	}
	// with the host named the scheme passes; the call then fails on the network (the name does not resolve), not on the scheme
	if err := run(spec(`,"insecureHosts":["nozza.example"]`)); err == nil || err.(*Error).Reason == ReasonHostNotAllowed {
		t.Fatalf("http with insecureHosts: %v", err)
	}
	// a host that is not allowed cannot be made insecure
	if _, err := ParseSpec([]byte(spec(`,"insecureHosts":["other.example"]`))); err == nil {
		t.Fatal("insecureHosts outside allowedHosts accepted")
	}
}

func TestComparisonFunctions(t *testing.T) {
	doc := map[string]any{"a": "2026-03-01", "n": float64(5)}
	for expr, want := range map[string]bool{
		"gte($.a, '2026-01-01')": true, "gte($.a, '2026-03-02')": false, "lte($.a, '2026-03-01')": true,
		"gte($.n, 5)": true, "lte($.n, 4)": false, "gte($.missing, '2026-01-01')": false,
		"and(gte($.n, 1), lte($.n, 9))": true, "and(gte($.n, 1), lte($.n, 3))": false, "or(lte($.n, 3), gte($.n, 5))": true, "or(lte($.n, 3), lte($.n, 4))": false,
	} {
		got, err := EvalExpr(expr, doc, nil)
		if err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", expr, got, err, want)
		}
	}
}

func TestSpecCategory(t *testing.T) {
	base := func(category string) string {
		return `{"category":"` + category + `",` + strings.TrimPrefix(specFor("example.com"), "{")
	}
	for _, ok := range []string{"", "electricity", "water_2", " internet "} {
		if _, err := ParseSpec([]byte(base(ok))); err != nil {
			t.Errorf("category %q: %v", ok, err)
		}
	}
	for _, bad := range []string{"Electricity", "2water", "a b", "electricity-bill", "x23456789012345678901234567890123"} {
		if _, err := ParseSpec([]byte(base(bad))); err == nil {
			t.Errorf("category %q must be refused", bad)
		}
	}
	s, _ := ParseSpec([]byte(base(" water ")))
	if s == nil || s.Category != "water" {
		t.Errorf("not trimmed: %+v", s)
	}
}

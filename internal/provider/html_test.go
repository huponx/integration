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

// A WebForms-like provider: the session cookie, the hidden fields that must come back, a 200 page for a refused login, a
// redirect for an accepted one, then a table of bills.
func webFormsProvider() *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/SignIn.aspx", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			http.SetCookie(w, &http.Cookie{Name: "ASP.NET_SessionId", Value: "sess-abc-123", HttpOnly: true})
			_, _ = w.Write([]byte(`<html><body><form id="aspnetForm" method="post" action="./SignIn.aspx">
<input type="hidden" name="__VIEWSTATE" value="vs/+==state-1" />
<input type="hidden" name="__EVENTVALIDATION" value="ev-77" />
<input type="hidden" name="ctl00_Raw" />
<input type="text" name="ctl00$txtUsername" /><input type="password" name="ctl00$txtPassword" />
<input type="submit" name="ctl00$btnLogin" value="Login" /></form></body></html>`))
			return
		}
		_ = r.ParseForm()
		c, err := r.Cookie("ASP.NET_SessionId")
		f := r.PostForm
		if err != nil || c.Value != "sess-abc-123" || f.Get("__VIEWSTATE") != "vs/+==state-1" || f.Get("__EVENTVALIDATION") != "ev-77" || !f.Has("ctl00_Raw") || f.Get("ctl00$btnLogin") != "Login" {
			http.Error(w, "bad form", 400)
			return
		}
		if f.Get("ctl00$txtPassword") != "pw-secret" {
			_, _ = w.Write([]byte(`<html><body><span id="lblError">Sai mật khẩu</span></body></html>`))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: ".ASPXAUTH", Value: "auth-token-999", HttpOnly: true})
		http.Redirect(w, r, "/Home.aspx", http.StatusFound)
	})
	authed := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if c, err := r.Cookie(".ASPXAUTH"); err != nil || c.Value != "auth-token-999" {
				http.Redirect(w, r, "/SignIn.aspx", http.StatusFound)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/Home.aspx", authed(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><body><span id="user">  Nguyen   Van A </span></body></html>`))
	}))
	mux.HandleFunc("/Bills.aspx", authed(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><body><table id="bills">
<tr><th>Kỳ</th><th>Tiền</th></tr>
<tr class="bill" data-id="B-03"><td class="period">03/2026</td><td class="amount">1.234.567 ₫</td><td><a class="pdf" href="/f/3.pdf">PDF</a></td></tr>
<tr class="bill" data-id="B-02"><td class="period">02/2026</td><td class="amount">980.500 ₫</td><td></td></tr>
</table></body></html>`))
	}))
	return httptest.NewServer(mux)
}

func webFormsSpec(host, rowAmount string) string {
	return `{
 "allowedHosts":["` + host + `"],
 "fields":[{"key":"username"},{"key":"password","secret":true}],
 "auth":[
  {"request":{"url":"http://` + host + `/SignIn.aspx","response":"html"}},
  {"request":{"method":"POST","url":"http://` + host + `/SignIn.aspx","response":"html","formFrom":"form#aspnetForm",
     "form":{"ctl00$txtUsername":"{{username}}","ctl00$txtPassword":"{{password}}","ctl00$btnLogin":"Login"}},
   "failIf":"#lblError","extract":{"who":"#user::text"}}
 ],
 "datasets":[{"id":"bills","kind":"invoice","every":"6h","steps":[
  {"request":{"url":"http://` + host + `/Bills.aspx","response":"html"},
   "list":"tr.bill","map":{"externalKey":"@data-id","name":"concat('Bill ',td.period::text)",
     "period":"concat(regex(td.period::text, '/(\\d+)'),'-',regex(td.period::text, '(\\d+)/'))","amountMinor":"` + rowAmount + `","currency":"'VND'","url":"concat('http://` + host + `', a.pdf@href)"}}]}]}`
}

func TestHTMLLoginCookiesAndTable(t *testing.T) {
	srv := webFormsProvider()
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	spec, err := ParseSpec([]byte(webFormsSpec(host, "int(num(td.amount::text))")))
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine()
	s := NewSession(spec, map[string]string{"username": "u", "password": "pw-secret"})
	if err := e.Authenticate(context.Background(), spec, s); err != nil {
		t.Fatal(err)
	}
	if s.Vars["who"] != "Nguyen Van A" {
		t.Fatalf("who = %q", s.Vars["who"])
	}
	d, _ := spec.Dataset("bills")
	res, err := e.RunDataset(context.Background(), spec, d, s, e.RangeFor(d, time.Time{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Records) != 2 || res.Records[0].ExternalKey != "B-03" || res.Records[0].Payload["amountMinor"] != int64(1234567) || res.Records[1].Payload["amountMinor"] != int64(980500) {
		t.Fatalf("%+v skipped=%d note=%s", res.Records, res.Skipped, res.Note)
	}
	// the period "03/2026" is rebuilt as 2026-03 with regex; the link is relative, the spec makes it absolute
	if res.Records[0].Payload["period"] != "2026-03" || res.Records[0].Payload["issuedOn"] != "2026-03-01" || res.Records[0].Payload["url"] != "http://"+host+"/f/3.pdf" {
		t.Fatalf("payload: %+v", res.Records[0].Payload)
	}
	// the cookies go with the session: a new session that restores them reads the table without logging in again
	exp := s.Exported()
	if exp[cookiesKey] == "" || !strings.Contains(exp[cookiesKey], "auth-token-999") {
		t.Fatalf("exported: %v", exp)
	}
	s2 := NewSession(spec, map[string]string{"username": "u", "password": "pw-secret"})
	s2.Restore(exp)
	res, err = e.RunDataset(context.Background(), spec, d, s2, e.RangeFor(d, time.Time{}))
	if err != nil || len(res.Records) != 2 {
		t.Fatalf("restored session: %v %+v", err, res)
	}
	// the cookies are secrets: they are in no trace and no message
	b, _ := json.Marshal(append(s.Trace, s2.Trace...))
	for _, secret := range []string{"auth-token-999", "sess-abc-123", "pw-secret", "vs/+==state-1"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("trace leaks %s", secret)
		}
		if strings.Contains(s.Mask("x "+secret), secret) && secret != "vs/+==state-1" {
			t.Errorf("%s is not masked", secret)
		}
	}
}

func TestHTMLLoginRefused(t *testing.T) {
	srv := webFormsProvider()
	defer srv.Close()
	spec, err := ParseSpec([]byte(webFormsSpec(strings.TrimPrefix(srv.URL, "http://"), "int(num(td.amount::text))")))
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine()
	// the page answers 200 with a message: failIf reads it
	err = e.Authenticate(context.Background(), spec, NewSession(spec, map[string]string{"username": "u", "password": "wrong-pw"}))
	if pe, ok := err.(*Error); !ok || pe.Reason != ReasonAuthFailed || pe.Retryable() {
		t.Fatalf("%#v", err)
	}
}

func TestHTMLSelectorNoMatch(t *testing.T) {
	srv := webFormsProvider()
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	// the page changed: the amount is not in td.amount any more
	spec, err := ParseSpec([]byte(webFormsSpec(host, "int(num(td.total::text))")))
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine()
	s := NewSession(spec, map[string]string{"username": "u", "password": "pw-secret"})
	if err := e.Authenticate(context.Background(), spec, s); err != nil {
		t.Fatal(err)
	}
	d, _ := spec.Dataset("bills")
	_, err = e.RunDataset(context.Background(), spec, d, s, e.RangeFor(d, time.Time{}))
	if pe, ok := err.(*Error); !ok || pe.Reason != ReasonSelector || !strings.Contains(pe.Message, "amountMinor") {
		t.Fatalf("%#v", err)
	}
	// the list selector matching nothing is a note in the trace, not a failure (a month may have no bills)
	spec.Datasets[0].Steps[0].List = "tr.nothing"
	s.Trace = nil
	if res, err := e.RunDataset(context.Background(), spec, d, s, e.RangeFor(d, time.Time{})); err != nil || len(res.Records) != 0 {
		t.Fatalf("%v %+v", err, res)
	}
	if b, _ := json.Marshal(s.Trace); !strings.Contains(string(b), "matched nothing") {
		t.Fatalf("trace: %s", b)
	}
	// a hidden field or a form that is not there is the same family
	spec2, _ := ParseSpec([]byte(webFormsSpec(host, "int(num(td.amount::text))")))
	spec2.Auth[1].Request.FormFrom = "form#gone"
	err = e.Authenticate(context.Background(), spec2, NewSession(spec2, map[string]string{"username": "u", "password": "pw-secret"}))
	if pe, ok := err.(*Error); !ok || pe.Reason != ReasonSelector {
		t.Fatalf("%#v", err)
	}
}

func TestHTMLRedirectsStayInsideAllowedHosts(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`<p>x</p>`)) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "cookie-value-1"})
		http.Redirect(w, r, other.URL+"/steal", http.StatusSeeOther)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	spec, err := ParseSpec([]byte(`{"allowedHosts":["` + host + `"],"auth":[{"request":{"method":"POST","url":"http://` + host + `/login","response":"html","form":{"a":"b"}}}],
	 "datasets":[{"id":"d","kind":"usage","every":"6h","steps":[{"request":{"url":"http://` + host + `/x","response":"html"},"list":"tr","map":{"meterId":"'a'","granularity":"'day'","periodStart":"td","quantity":"td","unit":"'kWh'"}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine()
	err = e.Authenticate(context.Background(), spec, NewSession(spec, nil))
	if pe, ok := err.(*Error); !ok || pe.Reason != ReasonHostNotAllowed {
		t.Fatalf("%#v", err)
	}
}

// A cookie of one host is never sent to another one, even when both are allowed.
func TestCookiesBelongToTheirHost(t *testing.T) {
	var got string
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Cookie")
		_, _ = w.Write([]byte(`<p>ok</p>`))
	}))
	defer b.Close()
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "only-for-a", Domain: "127.0.0.1"})
		_, _ = w.Write([]byte(`<p>ok</p>`))
	}))
	defer a.Close()
	ha, hb := strings.TrimPrefix(a.URL, "http://"), strings.TrimPrefix(b.URL, "http://")
	spec := &Spec{AllowedHosts: []string{ha, hb}}
	e := testEngine()
	s := NewSession(spec, nil)
	for _, u := range []string{"http://" + ha + "/", "http://" + hb + "/"} {
		if _, _, err := e.do(context.Background(), spec, s, Request{URL: u, Response: "html"}, "t"); err != nil {
			t.Fatal(err)
		}
	}
	if got != "" {
		t.Fatalf("host b received the cookies of host a: %q", got)
	}
}

func TestHTMLSpecValidation(t *testing.T) {
	ok := webFormsSpec("a.com", "int(num(td.amount::text))")
	if _, err := ParseSpec([]byte(strings.ReplaceAll(ok, "http://", "https://"))); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(string) string{
		"bad response": func(s string) string {
			return strings.Replace(s, `"response":"html","formFrom"`, `"response":"xml","formFrom"`, 1)
		},
		"bad selector":       func(s string) string { return strings.Replace(s, `"tr.bill"`, `"tr..bill["`, 1) },
		"jsonpath on a page": func(s string) string { return strings.Replace(s, `"tr.bill"`, `"$.rows[*]"`, 1) },
		"bad form selector":  func(s string) string { return strings.Replace(s, `form#aspnetForm`, `form[`, 1) },
		"bad regex":          func(s string) string { return strings.Replace(s, `'(\\d+)/'`, `'(\\d+'`, 1) },
		"formFrom with GET":  func(s string) string { return strings.Replace(s, `"method":"POST",`, ``, 1) },
		"json path leaf":     func(s string) string { return strings.Replace(s, `"@data-id"`, `"$.id"`, 1) },
		"num with no value":  func(s string) string { return strings.Replace(s, `num(td.amount::text)`, `num()`, 1) },
	} {
		if _, err := ParseSpec([]byte(strings.ReplaceAll(mod(ok), "http://", "https://"))); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

func TestExprRegexNumAndSelectors(t *testing.T) {
	cases := map[string]any{
		"num('1.234,56 ₫')":        1234.56,
		"num('1,234.56')":          1234.56,
		"num('1.234')":             1234.0,
		"num('12,5')":              12.5,
		"num('0.123')":             0.123,
		"endOfMonth('2026-02-10')": "2026-02-28",
		"endOfMonth('2026-12-01')": "2026-12-31",
		"if(lte('2026-01-31', '2026-03-20'), 'a', 'b')":  "a",
		"if(lte('2026-03-31', '2026-03-20'), 'a', 'b')":  "b",
		"num('-980.500 ₫')":                              -980500.0,
		"num('1.234.567')":                               1234567.0,
		"regex('INV-2026-0042', 'INV-(\\d+)-(\\d+)', 2)": "0042",
		"regex('abc', '\\d+')":                           nil,
		"regex('Hóa đơn 77', '\\d+')":                    "77",
	}
	for e, want := range cases {
		got, err := EvalExpr(e, nil, nil)
		if err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", e, got, err, want)
		}
	}
	for _, e := range []string{"regex('a')", "regex('a','(')", "num()", "num('x','y')"} {
		if CheckExpr(e) == nil {
			t.Errorf("%q must not parse", e)
		}
	}
	if _, err := EvalExpr("num('abc')", nil, nil); err == nil {
		t.Error("num of text without digits must fail")
	}
	// {{item.x}} on an element is an attribute, or its text
	doc, _ := parseHTML([]byte(`<ul><li data-id="7"><a href="/x?a=1&b=2">Xem  ngay</a></li></ul>`), "text/html")
	items, _ := Select(doc, "li")
	vars := map[string]any{"item": items[0]}
	for e, want := range map[string]any{"{{item.data-id}}": "7", "{{item.text}}": "Xem ngay", "a@href": "/x?a=1&b=2", "a::text || li::text": "Xem ngay"} {
		got, err := EvalExpr(e, items[0], vars)
		if err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", e, got, err, want)
		}
	}
	if got, err := renderString("/d?id={{item.data-id}}", vars, url.QueryEscape); err != nil || got != "/d?id=7" {
		t.Errorf("%q %v", got, err)
	}
}

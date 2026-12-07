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

// A site shaped like the sign-in page of Huewaco: the login must send the hidden fields back with the session cookie, a
// refused login is a 200 with a message. The grid of the bills has the shape of the real one.
func huewacoSite() *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/SignIn.aspx", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			http.SetCookie(w, &http.Cookie{Name: "ASP.NET_SessionId", Value: "sess-hw-1", HttpOnly: true})
			_, _ = w.Write([]byte(`<html><body><form method="post" action="./SignIn.aspx" id="aspnetForm">
<input type="hidden" name="__VIEWSTATE" value="/wEPDwUK-state" /><input type="hidden" name="__VIEWSTATEGENERATOR" value="A1B2C3" />
<input type="hidden" name="__EVENTVALIDATION" value="/wEdAAV-ev" /><input type="hidden" name="ctl00_ContentPlace_txtUsername_Raw" value="" />
<input name="ctl00$ContentPlace$txtUsername" type="text" /><input name="ctl00$ContentPlace$txtPassword" type="password" />
<input type="submit" name="ctl00$ContentPlace$btnLogin" value="Login" /></form></body></html>`))
			return
		}
		_ = r.ParseForm()
		f := r.PostForm
		if c, err := r.Cookie("ASP.NET_SessionId"); err != nil || c.Value != "sess-hw-1" || f.Get("__VIEWSTATE") != "/wEPDwUK-state" ||
			f.Get("__EVENTVALIDATION") != "/wEdAAV-ev" || !f.Has("ctl00_ContentPlace_txtUsername_Raw") || f.Get("ctl00$ContentPlace$btnLogin") != "Login" {
			http.Error(w, "bad postback", 400)
			return
		}
		if f.Get("ctl00$ContentPlace$txtPassword") != "good-pass" {
			_, _ = w.Write([]byte(`<html><body><span id="ctl00_ContentPlace_lblError">Sai tên đăng nhập hoặc mật khẩu</span></body></html>`))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: ".ASPXAUTH", Value: "auth-hw-9", HttpOnly: true})
		http.Redirect(w, r, "/Default.aspx", http.StatusFound)
	})
	mux.HandleFunc("/Default.aspx", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`<p>Xin chào</p>`)) })
	mux.HandleFunc("/TraCuuChiSoTieuThuNuoc.aspx", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(".ASPXAUTH"); err != nil || c.Value != "auth-hw-9" {
			http.Error(w, "login first", 403)
			return
		}
		// the shape of the real page: a form whose grid is empty until the postback of the button; the years are listed twice
		row := func(i, m, y, m3, amount, state string) string {
			return `<tr id="g_DXDataRow` + i + `" class="dxgvDataRow"><td class="dxgv">` + m + `</td><td class="dxgv">` + y + `</td><td class="dxgv">` + m3 +
				`</td><td class="dxgv"><span class="dxeBase" id="lblAmount">` + amount + `</span></td><td class="dxgv"><span>` + state + `</span></td></tr>`
		}
		rows := ""
		if r.Method == "POST" {
			_ = r.ParseForm()
			f := r.PostForm
			if f.Get("__VIEWSTATE") != "grid-state" || f.Get("ctl00$ContentPlace$txtCustomerCode") != "063623" || f.Get("ctl00$ContentPlace$btnXem") != "Xem chỉ số" {
				http.Error(w, "bad postback", 400)
				return
			}
			switch f.Get("ctl00$ContentPlace$ddlNam") {
			case "2025":
				rows = row("0", "11", "2025", "40", "403.798", "Hết nợ")
			case "2026":
				rows = row("0", "1", "2026", "35", "353.324", "Hết nợ") + row("1", "3", "2026", "46", "464.368", "Còn nợ")
			}
		}
		years := `<option value="2025">2025</option><option value="2026">2026</option>`
		_, _ = w.Write([]byte(`<form id="aspnetForm" method="post"><input type="hidden" name="__VIEWSTATE" value="grid-state"/>
<input name="ctl00$ContentPlace$txtCustomerCode" type="text"/><select name="ctl00$ContentPlace$ddlNam" id="ctl00_ContentPlace_ddlNam">` + years + years + `</select>
<input type="submit" name="ctl00$ContentPlace$btnXem" value="Xem chỉ số"/>
<table id="g_DXMainTable"><tr id="g_DXHeadersRow0"><td><table><tr><td>Tháng</td></tr></table></td><td><table><tr><td>Năm</td></tr></table></td></tr>` + rows + `</table></form>`))
	})
	return httptest.NewServer(mux)
}

func TestHuewacoLoginAndBills(t *testing.T) {
	srv := huewacoSite()
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	raw := strings.NewReplacer("https://huewaco.net.vn", "http://"+host, `"huewaco.net.vn"`, `"`+host+`"`).Replace(Huewaco)
	spec, err := provider.ParseSpec([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	e := provider.New(true)
	e.Now = func() time.Time { return time.Date(2026, 3, 20, 10, 0, 0, 0, time.UTC) }
	bad := provider.NewSession(spec, map[string]string{"username": "u", "password": "wrong-pass"})
	if err := e.Authenticate(context.Background(), spec, bad); err == nil || !strings.Contains(err.Error(), provider.ReasonAuthFailed) {
		t.Fatalf("a refused login must be auth_failed: %v", err)
	}
	s := provider.NewSession(spec, map[string]string{"username": "063623", "password": "good-pass"})
	if err := e.Authenticate(context.Background(), spec, s); err != nil {
		t.Fatal(err)
	}
	d, _ := spec.Dataset("bills")
	res, err := e.RunDataset(context.Background(), spec, d, s, e.RangeFor(d, time.Time{}))
	// two years, each listed twice: three bills once each
	if err != nil || len(res.Records) != 3 {
		t.Fatalf("%v %+v", err, res)
	}
	if r := res.Records[1]; r.ExternalKey != "HW-2026-01" || r.Payload["amountMinor"] != int64(353324) || r.Payload["period"] != "2026-01" || r.Payload["paid"] != true || r.Payload["issuedOn"] != "2026-01-31" || r.Payload["dueOn"] != "2026-02-10" || r.Payload["paidOn"] != "2026-01-31" {
		t.Fatalf("%+v", r)
	}
	// the bill of the month the run is in is issued the day it is seen, not at the end of the month
	if r := res.Records[2]; r.Payload["amountMinor"] != int64(464368) || r.Payload["paid"] != false || r.Payload["issuedOn"] != "2026-03-20" || r.Payload["dueOn"] != "2026-03-30" || r.Payload["paidOn"] != nil {
		t.Fatalf("%+v", r)
	}
	// seen paid for the first time within 45 days of the end of its month: paid the day it is seen
	rs, err := e.RunDataset(context.Background(), spec, d, s, provider.DateRange{From: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)})
	if err != nil || rs.Records[1].Payload["paidOn"] != "2026-02-20" {
		t.Fatalf("%v %+v", err, rs.Records[1].Payload)
	}
	u, _ := spec.Dataset("monthly")
	ures, err := e.RunDataset(context.Background(), spec, u, s, e.RangeFor(u, time.Time{}))
	if err != nil || len(ures.Records) != 3 {
		t.Fatalf("%v %+v", err, ures)
	}
	if r := ures.Records[1]; r.Payload["periodStart"] != "2026-01-01" || r.Payload["quantity"] != 35.0 || r.Payload["costMinor"] != int64(353324) || r.Payload["unit"] != "m3" {
		t.Fatalf("%+v", r.Payload)
	}
}

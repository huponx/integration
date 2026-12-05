// Package seed holds the providers the service starts with. They are added disabled when missing: an administrator tests
// the spec with a real login in the admin app and enables it. An existing provider is never touched (the spec is data an
// administrator owns).
package seed

import (
	"context"
	"encoding/json"

	"github.com/huponx/integration/internal/provider"
	"github.com/huponx/integration/internal/store"
)

// EVNCPC is the spec of the customer portal of EVN CPC (Central Vietnam), written from the adapter of the old x-bill
// project. The login request (POST /api/cskh/user/login, password grant, scope CSKH) was captured from the portal; the
// answer carries access_token and isShowCaptcha (truthy: a captcha is asked, the connection becomes action_required).
// The dataset "monthly" reads the history of the consumption (lichSuDienNangTieuThu): each row has a month of the current
// period (_HT) and the same month a year before (_QK), so the same answer is mapped twice, once per side, and the months of
// two years are kept for the comparison of the EVN web app. The request is made twice (a step that follows another step
// reads the answer of the one before, so the customers are asked again in between).
// The provider is added disabled: test it with a real login in the admin app, then enable it.
const EVNCPC = `{
  "category": "electricity",
  "allowedHosts": ["cskh-api.cpc.vn"],
  "fields": [
    {"key": "username", "label": "Username"},
    {"key": "password", "label": "Password", "secret": true}
  ],
  "auth": [
    {
      "request": {"method": "POST", "url": "https://cskh-api.cpc.vn/api/cskh/user/login",
                  "headers": {"Accept-Language": "vi", "Origin": "https://cskh.cpc.vn", "Referer": "https://cskh.cpc.vn/"},
                  "json": {"username": "{{username}}", "password": "{{password}}", "grant_type": "password", "scope": "CSKH",
                           "ThongTinCaptcha": {"captcha": "undefined", "token": "undefined"}}},
      "extract": {"token": "$.access_token"},
      "challenge": "$.isShowCaptcha"
    }
  ],
  "datasets": [
    {
      "id": "bills", "kind": "invoice", "every": "6h",
      "window": {"backfillDays": 365, "overlapDays": 90},
      "steps": [
        {"request": {"url": "https://cskh-api.cpc.vn/api/remote/customers/infos", "headers": {"Authorization": "Bearer {{token}}"}}},
        {"foreach": "$.customerCodes[*] || $.data.customerCodes[*]",
         "request": {"url": "https://cskh-api.cpc.vn/api/remote/customers/{{item.customerCode}}/payments?customerCode={{item.customerCode}}&fromDate={{from|01-02-2006}}%2000%3A00%3A00&toDate={{to|01-02-2006}}%2023%3A59%3A59&appType=Web&isLoad=1",
                     "headers": {"Authorization": "Bearer {{token}}", "Accept-Language": "vi"}},
         "list": "$.data[*] || $[*]",
         "map": {
           "externalKey": "concat({{item.customerCode}},'-',$.year,'-',pad($.month,2))",
           "name": "concat('EVN ',pad($.month,2),'/',$.year)",
           "period": "concat($.year,'-',pad($.month,2))",
           "amountMinor": "int($.totalAmount)",
           "currency": "'VND'",
           "issuedOn": "addMonths(concat($.year,'-',pad($.month,2),'-01'),1)",
           "dueOn": "addDays(addMonths(concat($.year,'-',pad($.month,2),'-01'),1),10)",
           "paid": "not($.isOwed)",
           "paidOn": "date($.details[0].paymentDate)"
         }}
      ]
    },
    {
      "id": "daily", "kind": "usage", "every": "24h", "combine": "sum",
      "steps": [
        {"request": {"url": "https://cskh-api.cpc.vn/api/remote/customers/infos", "headers": {"Authorization": "Bearer {{token}}"}}},
        {"foreach": "$.customerCodes[*] || $.data.customerCodes[*]", "optional": true,
         "request": {"url": "https://cskh-api.cpc.vn/api/remote/meter/rf/sl-tieu-thu-view?customerCode={{item.customerCode}}&orgCode={{item.orgCode}}",
                     "headers": {"Authorization": "Bearer {{token}}"}},
         "list": "$.data[*] || $[*]",
         "map": {
           "meterId": "{{item.customerCode}}",
           "granularity": "'day'",
           "periodStart": "date($.ngay, '2006-01-02T15:04:05', '2006-01-02')",
           "quantity": "$.sanLuongNgay",
           "average": "$.sanLuongTrungBinh",
           "unit": "'kWh'"
         }}
      ]
    },
    {
      "id": "monthly", "kind": "usage", "every": "24h",
      "steps": [
        {"request": {"url": "https://cskh-api.cpc.vn/api/remote/customers/infos", "headers": {"Authorization": "Bearer {{token}}"}}},
        {"foreach": "$.customerCodes[*] || $.data.customerCodes[*]", "optional": true,
         "request": {"url": "https://cskh-api.cpc.vn/api/remote/lichSuDienNangTieuThu?customerCode={{item.customerCode}}",
                     "headers": {"Authorization": "Bearer {{token}}", "Accept-Language": "vi"}},
         "list": "$.result[*]",
         "map": {
           "meterId": "{{item.customerCode}}",
           "granularity": "'month'",
           "periodStart": "concat($.NAM_HT,'-',pad($.THANG_HT,2),'-01')",
           "quantity": "$.DIEN_TTHU_HT",
           "costMinor": "int($.TONG_TIEN_HT)",
           "unit": "'kWh'"
         }},
        {"request": {"url": "https://cskh-api.cpc.vn/api/remote/customers/infos", "headers": {"Authorization": "Bearer {{token}}"}}},
        {"foreach": "$.customerCodes[*] || $.data.customerCodes[*]", "optional": true,
         "request": {"url": "https://cskh-api.cpc.vn/api/remote/lichSuDienNangTieuThu?customerCode={{item.customerCode}}",
                     "headers": {"Authorization": "Bearer {{token}}", "Accept-Language": "vi"}},
         "list": "$.result[*]",
         "map": {
           "meterId": "{{item.customerCode}}",
           "granularity": "'month'",
           "periodStart": "concat($.NAM_QK,'-',pad($.THANG_QK,2),'-01')",
           "quantity": "$.DIEN_TTHU_QK",
           "costMinor": "int($.TONG_TIEN_QK)",
           "unit": "'kWh'"
         }}
      ]
    }
  ]
}`

// Nozza is the spec of the resident portal of Nozza (NiceOffice), written from the login and the GetInvoices answer of
// its mobile client. The service answers only over http (its certificate is for another name), so the host is named in
// insecureHosts: the credentials cross the network in the clear, which is why that list exists per host and not as a
// switch. The invoice has no due date: the end of the period is used. The lines (Phí QLCC, Giữ xe, Tiền nước) are not in
// the list (its listDetail is always empty) but in GetDetail/{id}, read once per kept invoice; they become the items of
// the bill when they add up to the amount. Only the mapped fields are kept: that answer also holds personal data. The answer holds every invoice since the contract began and the
// provider offers no filter, so "where" keeps the ones not deleted and either unpaid (always followed) or whose period
// ended inside the window (a year on the first run, 120 days after).
const Nozza = `{
  "category": "building",
  "allowedHosts": ["serviceclient.niceoffice.vn"],
  "insecureHosts": ["serviceclient.niceoffice.vn"],
  "fields": [
    {"key": "username", "label": "Username"},
    {"key": "password", "label": "Password", "secret": true}
  ],
  "auth": [
    {
      "request": {"method": "POST", "url": "http://serviceclient.niceoffice.vn/api/auth/login",
                  "json": {"userName": "{{username}}", "password": "{{password}}"}},
      "extract": {"token": "$.data.accessToken", "userId": "$.data.userId"}
    }
  ],
  "datasets": [
    {
      "id": "bills", "kind": "invoice", "every": "6h",
      "window": {"backfillDays": 365, "overlapDays": 120},
      "steps": [
        {"request": {"url": "http://serviceclient.niceoffice.vn/api/ProductInvoice/GetInvoices/{{userId}}",
                     "headers": {"Authorization": "Bearer {{token}}"}},
         "list": "$.data[*]",
         "where": "and(not($.isDeleted), or(not($.isPayment), gte(date($.periodToDate, '2006-01-02T15:04:05'), {{from}})))",
         "map": {
           "externalKey": "$.code",
           "name": "concat('Nozza ',pad($.targetMonth,2),'/',$.targetYear)",
           "period": "concat($.targetYear,'-',pad($.targetMonth,2))",
           "amountMinor": "int($.amount)",
           "currency": "'VND'",
           "issuedOn": "date($.createdDate, '2006-01-02T15:04:05')",
           "dueOn": "date($.periodToDate, '2006-01-02T15:04:05')",
           "paid": "$.isPayment",
           "paidOn": "date($.receiptDate, '2006-01-02T15:04:05')"
         },
         "items": {
           "request": {"url": "http://serviceclient.niceoffice.vn/api/ProductInvoice/GetDetail/{{item.id}}",
                       "headers": {"Authorization": "Bearer {{token}}"}},
           "list": "$.data.listDetail[*]",
           "map": {"name": "concat($.priceName,' (',$.quantity,' × ',$.price,')')", "unitAmountMinor": "int($.finalTotal)"}}}
      ]
    }
  ]
}`

// Run adds the missing providers.
func Run(ctx context.Context, st *store.Store) error {
	var spec any
	if err := json.Unmarshal([]byte(EVNCPC), &spec); err != nil {
		return err
	}
	if err := st.SeedProvider(ctx, "evn", "EVN (electricity)", spec); err != nil {
		return err
	}
	var nz any
	if err := json.Unmarshal([]byte(Nozza), &nz); err != nil {
		return err
	}
	return st.SeedProvider(ctx, "nozza", "Nozza", nz)
}

// Validate is used by the tests: the seeded specs must pass the engine's validation.
func Validate() error {
	for _, raw := range []string{EVNCPC, Nozza} {
		if _, err := provider.ParseSpec([]byte(raw)); err != nil {
			return err
		}
	}
	return nil
}

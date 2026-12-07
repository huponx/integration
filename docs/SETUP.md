# Setting up integration

Every command below was run from the repository layout `t-projects/` (the folders `integration/`, `gocommon/`, `protos/`,
`db-migration/`, `gatekeeper/`, `billing/`, `web/` side by side).

## 1. Run it locally

Needs Go, Docker (Postgres and Redis come from `db-migration`), `openssl`, and for the web apps Node with pnpm.

```bash
# from the root of the workspace: Postgres + Redis + schema, identity, gatekeeper, workspace, integration, billing ...
make up                 # everything, with the web apps
make backend            # the same without the web apps
WITH_INTEGRATION=0 make up    # without this service
make status             # integration should be running on http://localhost:9097
make logs N=integration
```

`scripts/local.sh` starts it with the ports **9097** (gRPC) and **9112** (metrics), generates its client secret and its
credential key under `.local/` (`integration.secret`, `integration-credential.key`), and registers the client
`integration-dev` and the grants of billing (role `integration_record_reader` for `billing-dev`).

Run the service alone (after `make db` at the root, and with identity, workspace and the key in the environment):

```bash
cd integration
cp .env.example .env   # fill INTEGRATION_CLIENT_SECRET and INTEGRATION_CREDENTIAL_KEYS (step 2), then export the file
make run
make test              # go test -race ./... with INTEGRATION_TEST_POSTGRES_URL=postgres://postgres:postgres@localhost:5432/integration?sslmode=disable
```

The database tests share the database with a running stack: the test worker only claims the connections of its own workspace, and the running worker can still pick up the test's connection while the test provider is enabled and make `TestFlow` fail now and then, so prefer a throwaway database or `WITH_INTEGRATION=0`. Without `INTEGRATION_TEST_POSTGRES_URL` the database tests are skipped; the rest (engine, kinds, sealer, docs) always run.
A fake provider on your machine needs `INTEGRATION_ALLOW_PRIVATE_HOSTS=true make up` (http and private addresses are
refused otherwise; the service refuses this setting unless `ENV=local`).

## 2. The key that seals the credentials

```bash
echo "k1:$(openssl rand -base64 32)"     # -> INTEGRATION_CREDENTIAL_KEYS=k1:...
```

Format: `INTEGRATION_CREDENTIAL_KEYS=id:base64,id2:base64`. The **first** key seals new credentials, **every** key opens.
The id is stored with each credential (it must not contain `:`).

**Rotate**: generate `k2`, set `INTEGRATION_CREDENTIAL_KEYS=k2:...,k1:...` and restart. Old credentials still open and are
resealed with `k2` the next time their connection syncs (`key_id` in `integration_connections` shows which key each row
uses). When `SELECT key_id, count(*) FROM integration_connections WHERE credentials_sealed IS NOT NULL GROUP BY 1` shows
only `k2`, drop `k1`.

**Warning**: a lost key means every credential sealed with it is lost; users must enter their passwords again. Keep the
key in a secret store, never in git, never in logs, and back it up apart from the database.

## 3. Register it in the platform

Release order: `protos` → `db-migration` → `gocommon` → `integration` → `gatekeeper` → `identity` setup → `mm-deploy`/`mm-ansible` → `billing` → `web`.

1. **Migration** `db-migration/migrations/sql/V78__integration.sql` (tables `integration_*`, role
   `integration_record_reader`, `member` gets `integration:connection:use`). `V79` is for billing. Apply with `make migrate`
   in `db-migration`.
2. **Identity `SETUP_CONFIG`** (`scripts/local.sh` locally, `mm-deploy/applications/<env>/identity.yaml` in the clusters):
   the client `integration` (service_registrar), exchange policies gatekeeper→integration, integration→workspace,
   integration→identity, billing→integration, and the role `integration_record_reader` on the client `billing`. The client
   `integration` also needs `identity_user_purger` (purge of deleted accounts) and `workspace_directory_reader` (the
   orphan sweep, `INTEGRATION_ORPHAN_SWEEP_EVERY`, asks the workspace service which workspaces exist as the service
   itself; without the role the sweep fails with a permission error and removes nothing; `0` turns it off).
3. **Gateway** (`gatekeeper/routes.yaml`): the `/api/integration/...` routes and the capabilities `integration.use` and
   `integration.admin`; the upstream `integration` in `charts/gatekeeper/values.yaml`; then `make descriptors` in
   `gatekeeper` and `go test ./...`. `ListChanges` and `GetRecords` have no route on purpose.
4. **Deploy** `mm-deploy/applications/{dev,staging,production}/integration.yaml` and
   `infra-services/<env>/certificates/integration.yaml`; `mm-ansible`: the secrets `integration-client` and
   `integration-credential-key` (`scripts/gen-identity-secrets.sh` makes them). The chart is `charts/integration` of this
   repository, published by its CI.
5. **Billing** needs `BILLING_INTEGRATION_ADDR` (and `_INSECURE`, `_AUDIENCE`); without it the poll loop is off.

## 4. Configure a provider (admin app → Integrations)

A spec is JSON:

| Field | Meaning |
|---|---|
| `category` | optional, what the provider is about: `electricity`, `water`, `internet`... (lower case letters, digits, `_`; at most 32). An app lists only the providers of its own category (the electricity web app asks for `electricity`); a provider without one appears in none of them. Set it when a provider is added: the seed never rewrites a provider that exists (migration V87 gave `evn` and `nozza` theirs) |
| `allowedHosts` | the only hosts the engine may call (exact names; every URL must start with `https://<one of them>`) |
| `insecureHosts` | optional, hosts of `allowedHosts` that may be called over `http://` (a provider with no valid https, such as Nozza). The credentials then cross the network in the clear: use it only when the provider leaves no choice. Private addresses stay refused |
| `fields` | the form of the user: `{key, label?, secret?, optional?}`. Secret fields are sealed. Not allowed: `from`, `to`, `cursor`, `item` |
| `auth` | login steps: `request`, `extract` (`name → JSONPath`, kept as variables), `challenge` (a path; truthy means captcha/OTP → `action_required`), `failIf` (a path that, when it selects something, means the credentials were refused: the error message of a page that answers 200), `onFail` (`auth_failed` default) |
| `auth[].state`, `auth[].resume` | for a login that asks for a code: `state` keeps values of the challenge answer (`name → path`, for example a session id); `resume` says how the user answers: `inputs` (1 to 3 fields to type), `request` (sent with the inputs and the state as `{{variables}}`) and `extract` (the token). Without `resume` a challenge only says to act on the provider's site |
| `datasets` | `id`, `kind` (`invoice`, `usage`), `every` (`6h`, 15m to 720h), `window` (`backfillDays`, `overlapDays`), `combine: "sum"`, `keepFirst` (payload fields, such as `issuedOn`, that keep the value of the first run that saw the record: for a provider with no dates, `"issuedOn": "{{to}}"` is the day it was found), `steps` |
| step | `request`, `foreach` (JSONPath over the previous answer; `{{item.x}}`), `optional` (a failure is skipped), `save` (`name → path`), `list` + `map` (field of the kind → expression), `where` (an expression read on each element of `list`; a falsy answer drops it: `and(not($.isDeleted), gte($.date, {{from}}))`), `items` (`{request?, list, map}`: the lines of an invoice, read from each element of `list`, or from the answer of `request` when the lines are not in the list; `map` gives `name`, `unitAmountMinor` and optionally `quantity`) |
| request | `method` (`GET`/`POST`), `url`, `headers`, `json` or `form` (POST), `response` (`json` default, or `html`: the answer is a page), `formFrom` (POST: a CSS selector of a form of the last page read; its hidden inputs are sent, `form` overrides them); every string accepts `{{variable}}` |

Variables: the form fields, what `extract`/`save` took, `from`/`to` (`YYYY-MM-DD`, from `window`) and `item`.
JSONPath: `$`, `.name`, `['name']`, `[0]`, `[*]` (array elements), `.*` (object values), and `a || b` (first that selects something:
`$.data[*] || $[*]` reads both a wrapped and a bare array). Expressions: `'literal'`, numbers, `$.path`, `{{variable}}`,
`concat(...)`, `and(...)`, `or(...)`, `gte(a, b)`, `lte(a, b)` (numbers as numbers, dates `YYYY-MM-DD` as text; a missing value is never kept), `int(x)`, `date(x, layouts...)` (Go layouts; output `YYYY-MM-DD`), `pad(x, n)`, `not(x)`, `addDays(date, n)`, `addMonths(date, n)` (dates are `YYYY-MM-DD`), `lower`, `upper`, `trim`, `regex(value, pattern, group?)` (Go/RE2 pattern; the group, 1 by default, or the whole match when there is none; nothing when it does not match), `num(text)` (`1.234,56 ₫` → 1234.56, `1,234.56`, `1.234` = 1234, `12,5`; wrap it in `int()` for an amount), `eq(a, b)` (same text, trimmed, ignoring case: `eq(td:nth-child(5)::text, 'Hết nợ')` for `paid`), `if(condition, then, else)`, `endOfMonth(date)` (`YYYY-MM-DD`).
In a template, `{{from|01-02-2006}}` formats a date variable (`from`, `to`) with a Go layout, for providers that want another format.

A complete example (the fake provider of the end-to-end check; `invoice` with a token login):

```json
{
  "allowedHosts": ["127.0.0.1:9777"],
  "fields": [{"key": "username"}, {"key": "password", "secret": true}, {"key": "customerCode"}],
  "auth": [{
    "request": {"method": "POST", "url": "http://127.0.0.1:9777/login",
                "json": {"username": "{{username}}", "password": "{{password}}"}},
    "extract": {"token": "$.token"}
  }],
  "datasets": [{
    "id": "bills", "kind": "invoice", "every": "6h",
    "steps": [{
      "request": {"url": "http://127.0.0.1:9777/bills?code={{customerCode}}", "headers": {"Authorization": "Bearer {{token}}"}},
      "list": "$.data[*] || $[*]",
      "map": {
        "externalKey": "concat({{customerCode}},'-',$.year,'-',pad($.month,2))",
        "name": "concat('Bill ',$.month,'/',$.year)",
        "period": "concat($.year,'-',pad($.month,2))",
        "amountMinor": "int($.totalAmount)",
        "currency": "'VND'"
      }
    }]
  }]
}
```

An invoice with lines (for example `{"Id": "I1", "Total": 300, "ListDetail": [{"PriceName": "Day", "Price": 100, "Quantity": 2}, ...]}`) adds
`items` to the step; the lines become the items of the bill when they add up to the amount:

```json
"list": "$[*]",
"map": {"externalKey": "$.Id", "name": "$.Id", "amountMinor": "int($.Total)", "currency": "'VND'", "dueOn": "date($.DueDate)"},
"items": {"list": "$.ListDetail[*]", "map": {"name": "$.PriceName", "unitAmountMinor": "int($.Price)", "quantity": "int($.Quantity)"}}
```

When the list does not carry the lines and a second request per invoice does, give `items` a `request` (`{{item.x}}` is the invoice
element; it runs only for invoices kept by `where`, counts in the 200 calls of a run, and a failure drops the lines of that invoice only);
`list` is then read from its answer, and only the fields in `map` are kept:

```json
"items": {"request": {"url": "https://api.example.com/invoices/{{item.id}}", "headers": {"Authorization": "Bearer {{token}}"}},
          "list": "$.data.listDetail[*]", "map": {"name": "$.priceName", "unitAmountMinor": "int($.finalTotal)"}}
```

(`http://` is accepted only for a host named in `insecureHosts`, or everywhere with `INTEGRATION_ALLOW_PRIVATE_HOSTS=true` in local development; real providers use `https://`.) A `usage` dataset
maps `meterId`, `granularity`, `periodStart`, `quantity`, `unit` (and optionally `costMinor`, `average`); see `internal/seed/seed.go`
for the full EVN spec with `foreach` over the customers.

Flow: **Add a provider / Edit** → paste the spec → **Save** (a changed spec is a new `specVersion`, kept in the history,
and the provider is not enabled) → **Test**: fill the credentials (they exist only in that request) and Run → the panel shows
the masked trace (step, method, host, status, ms) and up to three mapped records per dataset → once the test passes with the
saved spec, switch **Enabled** on. Saving a changed spec for an enabled provider needs a new test first (`provider_not_tested`).

**When the provider changes its API**: edit the spec, Save, Test, enable. Connections keep their credentials and carry on
with the new spec; the history lets you load an older version into the editor.

Common errors in the Test panel and in a connection (`lastErrorReason`):

| Reason | Meaning | What to do |
|---|---|---|
| `auth_failed` | login refused (HTTP 401/403 or the login answer lacks the token) | wrong credentials: the user updates the password; the connection is `error` and is not retried |
| `action_required` | `challenge` was truthy (captcha/OTP) | the user signs in on the provider's site; syncing again is allowed |
| `host_not_allowed` | a URL or a redirect leaves `allowedHosts`, or is not https | fix `allowedHosts`/the URL |
| `provider_unavailable` | network error, 5xx, 429 | retried with backoff |
| `provider_rejected` | another 4xx | the API probably changed: fix the spec |
| `bad_response`, `response_too_large`, `limit_exceeded` | not JSON; more than 4 MiB; more than 200 calls or 5000 records or 50 `foreach` items | fix the spec |
| `mapping_failed` | no element passed the validation of the kind (the note names the field and the rule, not the value) | fix `map` |
| `selector_no_match` | html: a selector of `extract`, `formFrom` or `map` matched nothing (for `map`, the fields are named and no element could be mapped) | the page changed: fix the selector |
| `spec_invalid` | the spec fails validation (the message says where) | fix the spec |

**A provider that answers with pages (HTML)**: set `"response": "html"` on the requests that return a page. Everywhere a JSONPath is
expected (`extract`, `save`, `challenge`, `failIf`, `foreach`, `list`, `map`, `where`, `items`) write a CSS selector instead:

| Path | Selects |
|---|---|
| `tr.bill` | the elements (for `list` and `foreach`; as a value, their text) |
| `td.amount::text` | the text of the element, whitespace collapsed |
| `a.pdf@href` | an attribute of the element |
| `@data-id` | an attribute of the element the path is read on (the row, in `map`) |
| `a::text \|\| span::text` | the first alternative that selects something |

`list` selects elements, and each path of `map` is read **inside** that element (`td:nth-child(2)::text` is the second cell of the row). In a
URL or a form, `{{item.data-id}}` is an attribute of the element a `foreach` is on and `{{item.text}}` its text. A relative link is made
absolute in the spec: `concat('https://host.example', a.pdf@href)`.

The engine keeps the **cookies** of a run (per host: the cookie of one allowed host is never sent to another one), follows the
redirect that answers a `POST` of a page with a `GET` (inside `allowedHosts`, https and public addresses, like any redirect) and
keeps them in the sealed session, so a connection that answered a code is not asked to log in at each run. A form with state (ASP.NET
`__VIEWSTATE`, a CSRF token) is read with one GET, then sent with `formFrom`:

```json
"auth": [
  {"request": {"url": "https://portal.example.com/SignIn.aspx", "response": "html"}},
  {"request": {"method": "POST", "url": "https://portal.example.com/SignIn.aspx", "response": "html",
               "formFrom": "form#aspnetForm",
               "form": {"txtUser": "{{username}}", "txtPass": "{{password}}", "btnLogin": "Login"}},
   "failIf": "#lblError"}
]
```

A page that refuses the login still answers 200: name its error message in `failIf` (otherwise the run goes on and fails later). A
selector that matches nothing is `selector_no_match` (the page changed; see the table), except `list`, which matching nothing is a
note in the trace (a month can have no bills). The trace keeps hosts and statuses, never a page. **Not supported**: pages built by JavaScript (they
need a browser: a separate component, with the same `allowedHosts` and limits, if it is ever added), image captchas, PDF and CSV answers.
The seed `huewaco` is the example (login from its sign-in page, bills from the grid of `TraCuuChiSoTieuThuNuoc.aspx`): Test it with a real
account before enabling it. The seed never rewrites a provider that exists: to take a newer seed spec, paste it into the editor.

**A login that asks for a code (OTP, captcha)**: add `state` and `resume` to the step that has `challenge`:

```json
"auth": [{
  "request": {"method": "POST", "url": "https://api.example.com/login", "json": {"username": "{{username}}", "password": "{{password}}"}},
  "challenge": "$.needOtp",
  "state": {"otpToken": "$.otpToken"},
  "resume": {
    "inputs": [{"key": "code", "label": "Code"}],
    "request": {"method": "POST", "url": "https://api.example.com/verify", "json": {"token": "{{otpToken}}", "code": "{{code}}"}},
    "extract": {"token": "$.access_token"}
  },
  "extract": {"token": "$.access_token"}
}]
```

When the worker reaches the challenge, the connection becomes `action_required`, keeps `state` sealed for `INTEGRATION_CHALLENGE_TTL`
and the user gets an **Enter the code** button (and the notification of the failed login). The code goes to
`resume.request` and is stored nowhere; when the provider accepts it the connection is `active` and the session (what `extract` took) is
kept sealed for `INTEGRATION_SESSION_TTL`, so the worker does not log in (and ask for a code) at every run. Three refused codes drop the
challenge: syncing again makes the provider send a new one. When the provider stops taking the session, the worker forgets it and
logs in again, which asks for a code again. The **Test** of a spec like this passes as far as the code (the datasets are tried after a
real connection answers it).

**EVN CPC (`evn`)** is seeded disabled with the endpoints of the old adapter (customers, payments by month, consumption by day, and the history of the consumption by month: `monthly`, from `lichSuDienNangTieuThu`, where each row gives a month and the same month a year before, so the EVN web app compares two years; it is stored as `usage` records of granularity `month`).
The login request is **not in the repository**: replace the placeholder URL and body of `auth` with the real login of
`cskh-api.cpc.vn`, captured in the browser (Network tab) with your own account, check the captcha (`isShowCaptcha`) and the
terms of use, then Test and enable.

## 5. Add a consumer (an app that reads the data)

1. Give the app's OAuth client the role `integration_record_reader` (identity `SETUP_CONFIG`) and an exchange policy
   `<client>→integration`.
2. Map the client to a consumer name: `INTEGRATION_CONSUMER_CLIENTS=billing:bill,evn-app:evn` (that name is what a user ticks
   when connecting, and what `consumers`/`consumerSettings` use).
   A frontend-only app (the `evn` web app has no service client) still needs an entry for the name to be valid: use any client id
   that no real client uses (`evn-web:evn`, in the default).
3. Read the data, either:
   - from a service: `gocommon/integrationclient` (`New(conn)` on a connection with `grpcclient.WithServiceToken`, and `Fake`
     for tests): `ListChanges(ctx, "evn", cursor, 200)` and `GetRecords(...)`; keep the cursor in your own table (see
     `billing_integration_cursor`, a table of billing: integration never reads it, and you never read `integration_*` tables, only these RPCs) and treat a cursor below `min_available_id-1` or above `max_available_id` as lost. The
     settings the user gave for your consumer arrive in the payload as `_settings`.
   - from a frontend: `ListRecords` (`GET /api/integration/workspaces/{workspace_id}/connections/{connection_id}/records?kind=usage&granularity=day&from=2026-03-01&to=2026-03-31`)
     with `integration.use`; the UI parts are in `web/packages/integration-client` (`integrationApi`, `ConnectionsPage`,
     `ConnectDialog` with a `consumerSettings` slot).

## 6. Add a kind

In `internal/kinds/kinds.go`: `register(&Kind{Name, Fields (mappable keys), Required, Numeric (summed by combine), normalize})`.
`normalize` validates the mapped values, fills defaults, and returns the external key, the payload and `OccurredAt` (what the
record is about; it orders and filters `ListRecords`). Errors name a field and a rule, never a value. Add cases to
`kinds_test.go` and document the fields in the README. Nothing else changes: specs may use the kind at once.

## 7. Operate it

| Connection status | Meaning | Leaves when |
|---|---|---|
| `active` | synced on schedule | |
| `paused` | the user paused it | the user resumes |
| `error` | login refused (`auth_failed`) | the user updates the credentials (sync runs at once) |
| `action_required` | captcha/OTP asked | the user resumes/syncs after solving it |

- Retry: backoff 1m, 2m, 4m... at most 6h (+20% jitter); after `INTEGRATION_MAX_FAILURES_PER_DAY` failures in a UTC day the
  connection waits for the next day. A manual sync is allowed every `INTEGRATION_MANUAL_SYNC_MIN_GAP` (`sync_too_soon`).
- Audit: `SELECT created_at, action, detail FROM integration_audit WHERE connection_id = '...' ORDER BY id DESC`.
- Rules for code: never log a credential, a token or a response body; messages go through the engine's masking; the tests
  `TestFlow` (logs, audit, columns, test response contain no secret) and the sealer tests guard this.
- Deleting a connection deletes its sealed credentials, records, changes and schedule at once; the audit row stays.
- Incident checklist:
  - *A consumer says its cursor is lost* (`min_available_id`/`max_available_id`): it moves its cursor to `min_available_id-1`
    (or the maximum after a database reset). Billing does this itself (its daily reconcile loop).
  - *`credentials_unreadable`/"cannot be opened"*: the key is wrong or missing (check `INTEGRATION_CREDENTIAL_KEYS` and the
    `key_id` of the row). Restore the old key at the end of the list. The connection stays `active` and retries with the backoff, so it recovers by itself once the key is back; only if the key is lost for good do the users have to re-enter their passwords.
  - *Nothing syncs*: provider enabled? connection `active`? worker on (`INTEGRATION_WORKER_ENABLED`)? Look for `sync failed`
    lines in the log (they show the reason, not the data) and `next_sync_at` in `integration_sync_state`.
  - *A claim is stuck*: it expires after `INTEGRATION_LEASE`.

## 8. Notifications (the owner of a connection)

When a connection stops because of the user (status `error`: login refused or credentials unreadable; status
`action_required`: captcha/OTP asked), `integration` tells **its owner** (not the other members) through courier, once per
change of status. Retry-able failures (`provider_unavailable`...) send nothing, a connection that stays in `error` sends
nothing again, and fixing it sends nothing. The message carries the provider name, the connection label, the reason code and a
link to `<INTEGRATION_WEB_ORIGIN>/integrations`; never a password, a token or a provider response.

- Event type `integration.provider_login_failed` (category `integration`, channels in_app + push, template
  `integration_provider_login_failed`, en + vi). Data: `provider`, `connection`, `reason`, optional `link`. It is declared in
  `courier/internal/catalog/event_types.yaml` and the texts are in `courier/internal/notify/templates/{en,vi}/` (built into
  courier: no migration). **Roll courier out first**; until it knows the type, calls are rejected (`event_type_unknown`,
  logged, harmless). The portal lists the category in `web/apps/portal/src/i18n/{en,vi}.json`.
- Courier identity: courier accepts only the ServiceAccount tokens listed in `COURIER_AUTH_ALLOWED`
  (`mm-deploy/applications/<env>/courier.yaml`): `system:serviceaccount:application:integration` is added in all three
  environments. The chart mounts the token (volume `courier-token`, audience `courier`) and sets
  `INTEGRATION_COURIER_TOKEN_FILE`. No secret in `mm-ansible`. Locally courier does not authenticate services, so
  `scripts/local.sh` only passes `INTEGRATION_COURIER_TARGET=localhost:9091` and `INTEGRATION_WEB_ORIGIN=http://localhost:3001`.
  Identity needs nothing (no client or policy): courier looks the owner up with its own `user_directory` client.
- Config: `INTEGRATION_COURIER_TARGET` (empty: nothing is sent, a warning at start), `INTEGRATION_COURIER_TOKEN_FILE`,
  `INTEGRATION_COURIER_INSECURE` (`false` in the clusters), `INTEGRATION_WEB_ORIGIN` (empty: no link).
- Sending is best effort: a timeout of 10 s, an error is logged without data, the sync never waits for it.

## 9. Usage alerts (kWh of the month)

The owner of an electricity connection can ask to be told when the consumption of the **current month** passes a number of
kWh. The EVN web app writes the choice in `integration_connections.consumer_settings`:

```json
{"evn": {"tariff": {}, "forecast": "...", "alerts": {"monthKwh": [200, 300]}}}
```

`alerts.monthKwh` is a list of at most 5 positive numbers (kWh); absent or empty means no alert; bad entries are ignored and
the other keys are not read. After a sync of a dataset that stored `usage` records, the worker sums the daily records
(`granularity` day, `periodStart` in the month, all the meters of the connection) and sends one notification for each
threshold passed that was not told yet. The table `integration_usage_alerts` (V82) holds one row per
`(connection, month, threshold)`; the insert is the dedup, so two workers or two syncs never tell the same threshold twice,
and a threshold added later notifies when it is passed.

- The month is the current month in `Asia/Ho_Chi_Minh`. A month that ended never alerts, and old months stored by a backfill
  do not.
- If the consumption is already over a threshold when the alerts are first configured in the middle of a month, the owner is
  told once at the next sync.
- Event type `integration.usage_threshold` (category `integration`, channels in_app + push, severity warning, template
  `integration_usage_threshold`, en + vi). Data: `provider`, `connection`, `month` (YYYY-MM), `threshold` and `total` (kWh,
  at most one decimal), optional `link` (`INTEGRATION_USAGE_WEB_ORIGIN` + `/overview`). Idempotency key
  `integration:usage:<connection>:<month>:<threshold>`. It is declared in `courier/internal/catalog/event_types.yaml` with
  its templates: **roll courier out first** (unknown type: `event_type_unknown`, logged, harmless). Nothing is sent without
  `INTEGRATION_COURIER_TARGET`.

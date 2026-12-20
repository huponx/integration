# integration

Connects the accounts of the users at providers (electricity, water, internet...) and keeps what they publish as
**normalized records** that any app can read. The user gives a username and password once; a worker logs in over HTTP,
calls the JSON endpoints of the provider and stores the answers. The **bill** app imports the invoices as bills; a future
EVN usage app reads the consumption by day and month. Nothing here knows the apps: an app is a *consumer* with a name.

Setup step by step: [docs/SETUP.md](docs/SETUP.md).

## How it works

- **Provider**: a definition (`spec`, JSON) that an administrator edits in the admin app (Integrations). When the provider
  changes its API, the spec changes, not the code. A new spec version must pass a **Test** with a real login before the
  provider can be enabled.
- **Connection**: the account of a user at a provider, in a workspace. It holds the sealed credentials, the apps allowed to
  read its records (`consumers`, for example `["bill"]`) and their settings (`consumerSettings`).
- **Dataset**: one stream of a provider with a **kind** and its own schedule (`every`).
- **Record**: one normalized row, unique per `(connection, dataset, externalKey)`.
- **Kinds** (`internal/kinds`): `invoice` (externalKey, name, period, amountMinor, currency, issuedOn, dueOn, paid, paidOn, url,
  items) and `usage` (meterId, granularity `hour|day|month`, periodStart, quantity, unit, costMinor, average).
- **Change log** (`integration_changes`): every new record or changed payload (compared by hash) is one change. A consumer
  reads `ListChanges(after_id)` with its own cursor; `min_available_id`/`max_available_id` tell it when the cursor was lost.

```
admin: spec ──► integration_providers
user:  username/password ──► sealed (AES-256-GCM) ──► integration_connections
worker: claim due dataset ─► login ─► call endpoints ─► map + validate ─► integration_records + integration_changes
consumer (billing): ListChanges("bill", cursor) ─► GetRecords ─► import
frontend (EVN usage): ListRecords(connection, kind, from, to, granularity)
```

## Security

- Credentials are sealed with `gocommon/sealer` (AES-256-GCM, several keys for rotation); the additional data is
  `workspace_id|connection_id`, so a blob copied to another connection does not open. Only this service opens them, in
  memory, right before a run. No RPC returns them (only `hasCredentials`), updating overwrites, deleting removes them.
- The engine calls only hosts in the spec's `allowedHosts` (redirects included), https only, public addresses only
  (`gocommon/netsafe`), with limits on steps, calls, body size, time and records. The trace holds hosts and statuses, never
  paths, headers, bodies or values. Secret values are masked in every message.
- A login that asks for a code (OTP, captcha) with a `resume` in the spec puts the connection in `action_required`: the user types
  the code (`ResumeConnection`), it goes to the provider and is stored nowhere (three refused codes drop the challenge). The state
  of the challenge and the session the provider gives are sealed like the credentials.
- A refused login (`auth_failed`) stops the connection until the user updates it (no retry: it would lock the account). A
  network error or a 5xx backs off 1m, 2m, 4m... up to 6h and gives up for the day after `INTEGRATION_MAX_FAILURES_PER_DAY`.
- A connection belongs to its owner: only the owner lists, syncs, updates or deletes it and reads its records.
- A consumer reads only the connections that opted in to it, and its name comes from the OAuth client of the token
  (`INTEGRATION_CONSUMER_CLIENTS`), not from the request.
- `integration_audit` records create/update/delete, manual syncs and failures; it never holds a secret.

## Permissions

| Permission | Role | For |
|---|---|---|
| `integration:connection:use` | `member` | link, sync and read one's own connections |
| `integration:provider:admin` | `admin` (`*`) | providers, spec, test |
| `integration:record:read` | `integration_record_reader` (service) | `ListChanges`, `GetRecords` of the consumer |

## Configuration

Ports: gRPC **9097**, metrics **9112**. Every variable is in `.env.example`.

| Variable | Default | Meaning |
|---|---|---|
| `HOST`, `PORT` | `0.0.0.0`, `9097` | gRPC listen address |
| `METRICS_ADDR` | | metrics listen address (`:9112` locally) |
| `SHUTDOWN_TIMEOUT` | `15s` | graceful stop |
| `ENV` | | `local` turns on reflection and allows an http issuer |
| `POSTGRES_*`, `REDIS_*`, `LOG_*`, `GRPC_TLS_*` | | shared blocks of gocommon (Redis carries the realtime events; optional at runtime) |
| `INTEGRATION_ISSUER` | required | `iss` of the tokens of identity |
| `INTEGRATION_JWKS_URL` | required | where identity publishes its keys |
| `INTEGRATION_AUTH_AUDIENCE` | `integration` | `aud` of the tokens for this service |
| `INTEGRATION_TOKEN_URL` | required | token endpoint of identity |
| `INTEGRATION_CLIENT_ID` | required | client of this service at identity |
| `INTEGRATION_CLIENT_SECRET` | required | its secret |
| `INTEGRATION_WORKSPACE_ADDR` | required | workspace service (membership) |
| `INTEGRATION_WORKSPACE_INSECURE` | `true` | dial workspace without TLS |
| `INTEGRATION_WORKSPACE_AUDIENCE` | `workspace` | audience of the exchanged token |
| `INTEGRATION_MEMBERSHIP_TTL` | `10s` | cache of a membership (0 to 1m) |
| `INTEGRATION_IDENTITY_ADDR` | empty | where the permissions are registered; empty = not registered |
| `INTEGRATION_IDENTITY_INSECURE` | `true` | dial identity without TLS |
| `INTEGRATION_IDENTITY_AUDIENCE` | `identity` | audience for identity |
| `PERMISSIONS_SYNC_TIMEOUT` | `2m` | how long registration is retried |
| `INTEGRATION_CREDENTIAL_KEYS` | required | `id:base64(32 bytes)`, comma separated; the first seals |
| `INTEGRATION_CONSUMER_CLIENTS` | `billing:bill,billing-dev:bill,evn-web:evn` | OAuth client -> consumer name |
| `INTEGRATION_COURIER_TARGET` | empty | courier (gRPC) for the notification to the owner of a connection that stopped; empty = none sent (a warning at start) |
| `INTEGRATION_COURIER_TOKEN_FILE` | empty | projected ServiceAccount token (audience `courier`); empty on a laptop |
| `INTEGRATION_COURIER_INSECURE` | `true` | dial courier without TLS |
| `INTEGRATION_WEB_ORIGIN` | empty | bill web app; the notification links to `<origin>/integrations`; empty = no link |
| `INTEGRATION_USAGE_WEB_ORIGIN` | empty | EVN web app; the usage alert links to `<origin>/overview`; empty = no link |
| `INTEGRATION_ALLOW_PRIVATE_HOSTS` | `false` | http and private addresses for a fake provider; only with `ENV=local` |
| `INTEGRATION_WORKER_ENABLED` | `true` | run the sync loop in this replica |
| `INTEGRATION_SYNC_EVERY` | `15s` | how often the worker looks for due datasets |
| `INTEGRATION_SYNC_BATCH` | `20` | datasets claimed per pass |
| `INTEGRATION_SYNC_CONCURRENCY` | `4` | connections run at once |
| `INTEGRATION_LEASE` | `5m` | how long a claim is kept if the worker dies (at least 1m) |
| `INTEGRATION_MANUAL_SYNC_MIN_GAP` | `30s` | least time between two manual syncs |
| `INTEGRATION_CHALLENGE_TTL` | `10m` | how long the user has to type the code a provider asked for (1m to 1h) |
| `INTEGRATION_SESSION_TTL` | `12h` | how long the session kept after a code was accepted is used (1m to 168h) |
| `INTEGRATION_MAX_FAILURES_PER_DAY` | `12` | failures per UTC day before waiting for tomorrow |
| `INTEGRATION_CHANGE_RETENTION` | `720h` | how long changes are kept |
| `INTEGRATION_AUDIT_RETENTION` | `8760h` | how long the audit trail is kept; `0` keeps it for ever |
| `INTEGRATION_ORPHAN_SWEEP_EVERY` | `6h` | how often the worker removes what the service still holds for workspaces that no longer exist (see below); `0` turns it off, otherwise at least `10m`. Needs the role `workspace_directory_reader` for the client `integration`, and runs only with the worker (`INTEGRATION_WORKER_ENABLED`) |

## Data it owns, and what it never reads

The service owns the `integration_*` tables only (providers, connections with their sealed credentials, sync state, records, the change log and its counter, the audit trail). `workspace_id`, `owner_id` and `actor_id` are plain uuid columns without a foreign key: the workspaces and the users belong to other services, and the service reads them only through RPC (`workspaceclient` to check a membership, `identityclient` for deleted accounts). No SQL touches `workspace_*` or `identity_*` tables.

What it cleans up itself, since nothing cascades from the other services any more:

- **A workspace is reset or deleted:** the workspace service calls `ResetWorkspaceData` (role `integration_workspace_resetter`). With `remove = true` (the workspace is being deleted) it also deletes the audit rows of the workspace. Idempotent.
- **An account is deleted:** every 10 minutes the worker asks identity for the deleted users it has not purged (`ListDeletedUsers`), deletes the connections they own (sealed credentials, sync state, records and changes with them), clears `integration_audit.actor_id` and marks the user purged (`MarkUserPurged`). The client needs the role `identity_user_purger` and the service name `integration` must be in `IDENTITY_PURGE_SERVICES` for identity to delete the user row. No new variable: it uses the identity connection of the permission sync (`INTEGRATION_IDENTITY_ADDR`).
- **The orphan sweep:** no foreign key removes the rows of a workspace that was deleted, so something can be left behind (a delete that stopped half way while a service was down, or a page that was still open when its workspace went away). Every `INTEGRATION_ORPHAN_SWEEP_EVERY` (first run after one interval) the worker lists the workspace ids found in any `integration_` table with a `workspace_id` column (`Store.WorkspaceIDs`, from the catalog, so a new table is covered), asks the workspace service which of them exist (`workspaceclient.Sweeper`, as the service itself with the role `workspace_directory_reader`, not on behalf of a user) and removes the data of the others with the same code as `ResetWorkspaceData` with `remove = true`. It removes nothing on a guess: a workspace counts as gone only after an uncached lookup says NOT_FOUND, any other error of the workspace service stops the run, a page of ten or more ids that the workspace service knows none of is refused (wrong database), and one run removes at most 20 workspaces. It logs one line per run (`orphan sweep`, with `checked` and `removed`).

## Setup (one time)

Commands use the [GitHub CLI](https://cli.github.com) (`gh auth login` first, with admin rights on the repositories). Package visibility and access are set in the GitHub UI (package settings). Steps 2 to 5 and the rulesets are the same as for every service: the full commands and the JSON are in [dictionary](../dictionary/README.md#setup-one-time) (steps 1 to 7), with `integration` instead of `dictionary`.

1. **Create the repository** `huponx/integration` and push this folder (`git init`, `gh repo create huponx/integration --private --source . --push`). Until `protogen` has a tag with `integration/v1`, `go.mod` cannot resolve the stubs: use the Go workspace of the monorepo (`go.work`), and pin the tag as soon as it exists (`go get github.com/huponx/protogen/go@<tag> && make tidy`).

2. **Publish `huponx/actions`** (a release exists and the floating `v1` tag points to it; other repositories may use its workflows), **the token for `mm-deploy`** (`BOT_TOKEN`, or `DEPLOY_APP_ID` and `DEPLOY_APP_PRIVATE_KEY`) and the **workflow permissions** (`default_workflow_permissions=write`): dictionary steps 2, 3 and 5.

3. **GHCR packages**: after the first `main` run the packages `integration` and `charts/integration` exist. Link each to the repository (package settings, "Manage Actions access", role Write) and give the ArgoCD clusters pull access.

4. **Branch rulesets** for `main` (PR required, squash only, no force push or deletion) and for `release*` (merge or squash): the JSON and the `gh api` commands are in dictionary step 7. Merge the workflows to `main` first, while `main` is unprotected: status checks only show up in the ruleset picker after they have run once. The required checks are `pr / contract`, `pr / lint-test` and `pr / build / build (integration)`; confirm the names with `gh pr checks <pr>` after the first PR run. Rulesets on a private repository need a paid GitHub plan.

5. **Database**: let the Flyway Job `db-migration-integration` (`db-migration/migrations/integration`) create the `integration_*` tables before the first deployment (the membership comes from the workspace service, so nothing of `workspace` is read from the database). The service has its own database `integration` and the user `integration-user-rw` (Secret `postgres-integration-rw-credentials`).

6. **Identity: the client, the policies and the permissions.**
   - The OAuth client `integration` (confidential, resource `integration`, role `service_registrar`, grants `client_credentials` and `urn:ietf:params:oauth:grant-type:token-exchange`) and the exchange policies `gatekeeper -> integration` (max depth 1), `billing -> integration` (max depth 2), `integration -> workspace` (max depth 2) and `integration -> identity` (max depth 1) are in the `SETUP_CONFIG` of `mm-deploy` `applications/<env>/identity.yaml`. The setup Job only adds policies: switch `setup.enabled` on for one sync, then off again. The `billing` client also needs the role `integration_record_reader` (it reads the records of a connection).
   - Secrets (never in git; `make identity-secrets` in `mm-ansible` creates them, see its `k8s_secrets`): `integration-client` (key `secret`, mounted as `INTEGRATION_CLIENT_SECRET`) and `integration-credential-key` (key `keys`, `k1:<base64 of 32 bytes>`, mounted as `INTEGRATION_CREDENTIAL_KEYS`). **Back the credential key up**: it encrypts the provider logins at rest, and losing it makes every connection unreadable (rotate by prepending a new `id:key`, never by replacing).
   - At start integration registers its permissions (`integration:connection:use`, `integration:provider:admin`, `integration:record:read`) with identity; give the first to the `member` role and the second to the administrators (Roles in the admin app).

7. **TLS and courier**:
   - the certificate of the gRPC port is `mm-deploy/infra-services/<env>/certificates/integration.yaml` (cert-manager writes the Secret `integration-grpc-tls`; apply it before the first sync);
   - a connection that stops notifies its owner through courier: `application:integration` is in `COURIER_AUTH_ALLOWED` of `applications/<env>/courier.yaml`, and **courier is deployed first** (its catalog must know `integration.provider_login_failed` and the usage alert);
   - `INTEGRATION_WEB_ORIGIN` (bill) and `INTEGRATION_USAGE_WEB_ORIGIN` (evn) are the origins of the links of the notifications.

8. **`mm-deploy`**: `applications/<env>/integration.yaml` exists with the placeholder `targetRevision: "0.0.0"`: set it to the version published by the first run of the `main` flow (later versions come from the deployment PRs); check `INTEGRATION_ISSUER`, the workspace, identity and courier addresses and the database settings. Required checks on `mm-deploy` `main`: `ci`, `diff`, `cve`, `pr-title`.

9. **gatekeeper and the web apps**: the routes `/api/integration/...` and the upstream `integration` are part of the gatekeeper release (`gatekeeper/routes.yaml`, rebuild `descriptors.binpb` with `make descriptors`). Release order: `db-migration`, `courier`, `integration`, `gatekeeper`, then the web apps (`admin`, `bill`, `evn`).

10. **Environments**: `dev` and `staging` are `enabled: false` in `.github/config/ci.yaml`; remove that line once their ArgoCD and `applications/<env>` exist. For production add `reviewers` and keep `automerge` off.

11. **Providers**: EVN, Nozza and Huewaco (HTML pages) are added disabled at the first start; test each with a real login in the admin app (Integrations: Spec, Test, Activate) and enable it. See [docs/SETUP.md](docs/SETUP.md).

12. **Verify**:

    ```bash
    gh secret list -R huponx/integration && gh variable list -R huponx/integration
    gh run list -R huponx/integration --workflow main.yml --limit 1        # after a merge into main
    gh pr list -R huponx/mm-deploy --label automerge                        # the deployment PR
    kubectl -n application get pods -l app.kubernetes.io/name=integration   # running, and the permissions registered (see its log)
    ```

## Develop

```
make test    # go test -race ./... ; the database tests need INTEGRATION_TEST_POSTGRES_URL (make sets it)
make run     # go run ./cmd/integration (reads the environment)
```

The repository root `make up` starts it with the rest (`WITH_INTEGRATION=0` skips it).
EVN (`evn`, EVN CPC) and Nozza (`nozza`, NiceOffice; http only, named in `insecureHosts`) are added disabled at start: test each with a real login in the admin app, then enable it (SETUP.md).

## Metrics

`/metrics` (`METRICS_ADDR`) has the RPC metrics and the background job metrics of gocommon (`worker_job_*`, label `task`: sync, purge, purge_users, orphan_sweep) and integration's own (`internal/metrics`): `integration_connections{provider,status}`, `integration_connections_failing{provider}`, `integration_sync_lag_seconds{provider}` (how long a due sync has waited past its time), `integration_oldest_ok_age_seconds{provider}`, `integration_dependency_up` (read from the database on a scrape, kept 30 s: take the `max`), and from the worker `integration_syncs_total{provider,result}` (`ok`, or the reason of a failure), `integration_sync_duration_seconds{provider}` and `integration_records_changed_total`. Rules and dashboard: `mm-monitoring` (`rules/integration.yaml`, `dashboards/integration.json`).

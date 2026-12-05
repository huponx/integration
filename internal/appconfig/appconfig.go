// Package appconfig is the environment configuration of the integration service.
package appconfig

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/huponx/gocommon/config"
	"github.com/huponx/gocommon/sealer"
)

// Integration is the configuration of the gRPC server and the sync worker. Every variable has the prefix INTEGRATION_
// except the shared blocks of gocommon (HOST, PORT, LOG_*, POSTGRES_*, METRICS_ADDR, GRPC_TLS_*).
type Integration struct {
	config.Log
	config.Postgres
	// REDIS_*: the bus of the realtime events. Optional at runtime: without a reachable Redis the service works, only the
	// devices do not learn of a change at once.
	config.Redis
	config.Metrics
	// GRPCTLS: the certificate integration serves gRPC with and the CA it trusts when it dials the other services securely.
	config.GRPCTLS

	Host            string        `env:"HOST" envDefault:"0.0.0.0"`
	Port            int           `env:"PORT" envDefault:"9097"`
	ShutdownTimeout time.Duration `env:"SHUTDOWN_TIMEOUT" envDefault:"15s"`

	// Issuer, JWKSURL and AuthAudience verify the tokens identity issues for this service.
	Issuer       string `env:"INTEGRATION_ISSUER,required"`
	JWKSURL      string `env:"INTEGRATION_JWKS_URL,required"`
	AuthAudience string `env:"INTEGRATION_AUTH_AUDIENCE" envDefault:"integration"`

	// The client of this service at identity: it exchanges the token of a request for the workspace audience and asks for
	// service tokens (permission registration).
	TokenURL     string `env:"INTEGRATION_TOKEN_URL,required"`
	ClientID     string `env:"INTEGRATION_CLIENT_ID,required"`
	ClientSecret string `env:"INTEGRATION_CLIENT_SECRET,required"`

	// The workspace service tells who belongs to a workspace; required: nobody may enter a workspace unchecked.
	WorkspaceAddr     string        `env:"INTEGRATION_WORKSPACE_ADDR,required"`
	WorkspaceInsecure bool          `env:"INTEGRATION_WORKSPACE_INSECURE" envDefault:"true"`
	WorkspaceAudience string        `env:"INTEGRATION_WORKSPACE_AUDIENCE" envDefault:"workspace"`
	MembershipTTL     time.Duration `env:"INTEGRATION_MEMBERSHIP_TTL" envDefault:"10s"`

	// IdentityAddr is where the permissions of this service are registered (permissions.proto). Empty: not registered.
	IdentityAddr           string        `env:"INTEGRATION_IDENTITY_ADDR"`
	IdentityInsecure       bool          `env:"INTEGRATION_IDENTITY_INSECURE" envDefault:"true"`
	IdentityAudience       string        `env:"INTEGRATION_IDENTITY_AUDIENCE" envDefault:"identity"`
	PermissionsSyncTimeout time.Duration `env:"PERMISSIONS_SYNC_TIMEOUT" envDefault:"2m"`

	// CredentialKeys seals the credentials of the users: "id:base64(32 bytes),id2:base64". The first key seals, every
	// key opens (rotation: put the new key first, keep the old one until every connection was resealed).
	CredentialKeys []string `env:"INTEGRATION_CREDENTIAL_KEYS,required" envSeparator:","`

	// ConsumerClients maps the OAuth client of a calling service to the consumer name it reads as: "billing:bill".
	// The consumer of ListChanges/GetRecords comes from here (the token), never from the request.
	ConsumerClients []string `env:"INTEGRATION_CONSUMER_CLIENTS" envSeparator:"," envDefault:"billing:bill,billing-dev:bill,evn-web:evn"`

	// Notifications to the owner of a connection that stopped (login refused, captcha/OTP asked) go through courier.
	// CourierTarget empty: none are sent. CourierTokenFile is the projected ServiceAccount token (audience courier; empty on
	// a laptop, a local courier does not authenticate services). WebOrigin is the bill web app the link points to
	// (<origin>/integrations); empty: no link.
	CourierTarget    string `env:"INTEGRATION_COURIER_TARGET"`
	CourierTokenFile string `env:"INTEGRATION_COURIER_TOKEN_FILE"`
	CourierInsecure  bool   `env:"INTEGRATION_COURIER_INSECURE" envDefault:"true"`
	WebOrigin        string `env:"INTEGRATION_WEB_ORIGIN"`
	// UsageWebOrigin is the EVN web app the usage notification links to (<origin>/overview); empty: no link.
	UsageWebOrigin string `env:"INTEGRATION_USAGE_WEB_ORIGIN"`

	// AllowPrivateHosts lets the engine call private addresses and http:// URLs (a fake provider in local development).
	// Refused outside ENV=local.
	AllowPrivateHosts bool `env:"INTEGRATION_ALLOW_PRIVATE_HOSTS" envDefault:"false"`

	// The sync worker (internal/worker).
	WorkerEnabled     bool          `env:"INTEGRATION_WORKER_ENABLED" envDefault:"true"`
	SyncEvery         time.Duration `env:"INTEGRATION_SYNC_EVERY" envDefault:"15s"`
	SyncBatch         int           `env:"INTEGRATION_SYNC_BATCH" envDefault:"20"`
	SyncConcurrency   int           `env:"INTEGRATION_SYNC_CONCURRENCY" envDefault:"4"`
	Lease             time.Duration `env:"INTEGRATION_LEASE" envDefault:"5m"`
	ManualSyncMinGap  time.Duration `env:"INTEGRATION_MANUAL_SYNC_MIN_GAP" envDefault:"30s"`
	MaxFailuresPerDay int           `env:"INTEGRATION_MAX_FAILURES_PER_DAY" envDefault:"12"`
	// ChallengeTTL: how long a user has to type the code a provider asked for; SessionTTL: how long the session kept after
	// a code was answered is used before the next login (which may ask for a code again).
	ChallengeTTL    time.Duration `env:"INTEGRATION_CHALLENGE_TTL" envDefault:"10m"`
	SessionTTL      time.Duration `env:"INTEGRATION_SESSION_TTL" envDefault:"12h"`
	ChangeRetention time.Duration `env:"INTEGRATION_CHANGE_RETENTION" envDefault:"720h"`
	// AuditRetention is how long the audit trail (connections, syncs, login failures) is kept; 0 keeps it for ever.
	AuditRetention time.Duration `env:"INTEGRATION_AUDIT_RETENTION" envDefault:"8760h"`
	// OrphanSweepEvery is how often the data of workspaces that no longer exist is removed (the workspace service is
	// asked about every workspace id integration holds rows for); 0 turns the sweep off, otherwise at least 10m. It
	// needs the role workspace_directory_reader for the client of this service.
	OrphanSweepEvery time.Duration `env:"INTEGRATION_ORPHAN_SWEEP_EVERY" envDefault:"6h"`
}

// Addr is the gRPC listen address.
func (c Integration) Addr() string { return fmt.Sprintf("%s:%d", c.Host, c.Port) }

// IsLocal reports a local development run (reflection on, http JWKS allowed).
func (c Integration) IsLocal() bool { return strings.EqualFold(c.Env, "local") }

// ConsumerMap parses ConsumerClients into client id -> consumer.
func (c Integration) ConsumerMap() (map[string]string, error) {
	m := map[string]string{}
	for _, e := range c.ConsumerClients {
		client, consumer, ok := strings.Cut(strings.TrimSpace(e), ":")
		if !ok || client == "" || consumer == "" {
			return nil, fmt.Errorf("INTEGRATION_CONSUMER_CLIENTS entries look like client:consumer, got %q", e)
		}
		m[client] = consumer
	}
	return m, nil
}

func httpURL(name, v string) error {
	if u, err := url.Parse(v); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%s must be an http(s) URL, got %q", name, v)
	}
	return nil
}

// Validate rejects settings that would start the service unsafely or uselessly. It never prints a key.
func (c Integration) Validate() error {
	if err := config.ValidatePort(c.Port); err != nil {
		return err
	}
	if strings.TrimSpace(c.AuthAudience) == "" || strings.TrimSpace(c.WorkspaceAudience) == "" {
		return fmt.Errorf("INTEGRATION_AUTH_AUDIENCE and INTEGRATION_WORKSPACE_AUDIENCE must not be blank")
	}
	if !c.IsLocal() && !strings.HasPrefix(c.Issuer, "https://") {
		return fmt.Errorf("INTEGRATION_ISSUER must be https outside ENV=local")
	}
	if err := httpURL("INTEGRATION_JWKS_URL", c.JWKSURL); err != nil {
		return err
	}
	if err := httpURL("INTEGRATION_TOKEN_URL", c.TokenURL); err != nil {
		return err
	}
	if _, err := sealer.New(c.CredentialKeys); err != nil {
		return fmt.Errorf("INTEGRATION_CREDENTIAL_KEYS: %w", err)
	}
	if _, err := c.ConsumerMap(); err != nil {
		return err
	}
	if c.AllowPrivateHosts && !c.IsLocal() {
		return fmt.Errorf("INTEGRATION_ALLOW_PRIVATE_HOSTS is only for ENV=local")
	}
	if c.WebOrigin != "" {
		if err := httpURL("INTEGRATION_WEB_ORIGIN", c.WebOrigin); err != nil {
			return err
		}
	}
	if c.UsageWebOrigin != "" {
		if err := httpURL("INTEGRATION_USAGE_WEB_ORIGIN", c.UsageWebOrigin); err != nil {
			return err
		}
	}
	if c.OrphanSweepEvery != 0 && c.OrphanSweepEvery < 10*time.Minute {
		return fmt.Errorf("INTEGRATION_ORPHAN_SWEEP_EVERY must be 0 (off) or at least 10m")
	}
	if c.MembershipTTL < 0 || c.MembershipTTL > time.Minute {
		return fmt.Errorf("INTEGRATION_MEMBERSHIP_TTL must be between 0 and 1m")
	}
	if c.SyncEvery < time.Second || c.SyncBatch < 1 || c.SyncConcurrency < 1 || c.Lease < time.Minute {
		return fmt.Errorf("INTEGRATION_SYNC_EVERY >= 1s, INTEGRATION_SYNC_BATCH >= 1, INTEGRATION_SYNC_CONCURRENCY >= 1 and INTEGRATION_LEASE >= 1m are required")
	}
	if c.ChallengeTTL < time.Minute || c.ChallengeTTL > time.Hour || c.SessionTTL < time.Minute || c.SessionTTL > 7*24*time.Hour {
		return fmt.Errorf("INTEGRATION_CHALLENGE_TTL must be between 1m and 1h and INTEGRATION_SESSION_TTL between 1m and 168h")
	}
	if c.MaxFailuresPerDay < 1 {
		return fmt.Errorf("INTEGRATION_MAX_FAILURES_PER_DAY must be at least 1")
	}
	return nil
}

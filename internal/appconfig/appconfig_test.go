package appconfig

import (
	"encoding/base64"
	"strings"
	"testing"
)

func valid() Integration {
	key := "k1:" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	c := Integration{Port: 9097, AuthAudience: "integration", WorkspaceAudience: "workspace", Issuer: "http://x", JWKSURL: "http://x/jwks", TokenURL: "http://x/t",
		CredentialKeys: []string{key}, ConsumerClients: []string{"billing:bill"}, SyncEvery: 15e9, SyncBatch: 1, SyncConcurrency: 1, Lease: 60e9, MaxFailuresPerDay: 1, ChallengeTTL: 600e9, SessionTTL: 43200e9}
	c.Env = "local"
	return c
}

func TestValidate(t *testing.T) {
	if err := valid().Validate(); err != nil {
		t.Fatal(err)
	}
	c := valid()
	c.CredentialKeys = []string{"k1:short"}
	if err := c.Validate(); err == nil || strings.Contains(err.Error(), "short") && !strings.Contains(err.Error(), "32 bytes") {
		t.Fatalf("a bad key must be refused without echoing it: %v", err)
	}
	c = valid()
	c.ConsumerClients = []string{"nocolon"}
	if c.Validate() == nil {
		t.Fatal("bad consumer map")
	}
	c = valid()
	c.Env = "production"
	c.Issuer = "https://x"
	c.AllowPrivateHosts = true
	if c.Validate() == nil {
		t.Fatal("private hosts outside local")
	}
}

func TestValidateChallengeAndSessionTTL(t *testing.T) {
	c := valid()
	c.ChallengeTTL = 0
	if c.Validate() == nil {
		t.Fatal("a challenge that cannot be answered")
	}
	c = valid()
	c.SessionTTL = 8 * 24 * 3600e9
	if c.Validate() == nil {
		t.Fatal("a session of more than a week")
	}
}

func TestValidateUsageWebOrigin(t *testing.T) {
	c := valid()
	c.UsageWebOrigin = "http://localhost:3006"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.UsageWebOrigin = "ftp://evn"
	if c.Validate() == nil {
		t.Fatal("not an http(s) origin")
	}
	c.UsageWebOrigin = ""
	if err := c.Validate(); err != nil {
		t.Fatal("empty means no link")
	}
}

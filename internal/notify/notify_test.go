package notify

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/integration/internal/store"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type fakeCourier struct {
	mu   sync.Mutex
	reqs []notifyclient.Request
	err  error
	wait chan struct{}
}

func (f *fakeCourier) Notify(ctx context.Context, r notifyclient.Request) (notifyclient.Result, error) {
	if f.wait != nil {
		select {
		case <-f.wait:
		case <-ctx.Done():
			return notifyclient.Result{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, r)
	return notifyclient.Result{Queued: 1}, f.err
}

func change(status, reason string) store.StatusChange {
	return store.StatusChange{Changed: true, ConnectionID: "c1", WorkspaceID: "w1", OwnerID: "u1", ProviderID: "evn", ProviderName: "EVN CPC", Label: "Home", Status: status, Reason: reason}
}

func TestSentToTheOwnerOnError(t *testing.T) {
	f := &fakeCourier{}
	n := New(f, nil, WithOrigin("https://bill.example.com/"))
	n.ConnectionFailed(context.Background(), change("error", "auth_failed"))
	n.Wait()
	if len(f.reqs) != 1 {
		t.Fatalf("sent %d", len(f.reqs))
	}
	r := f.reqs[0]
	if r.EventType != "integration.provider_login_failed" || len(r.UserIDs) != 1 || r.UserIDs[0] != "u1" || len(r.Recipients) != 0 {
		t.Fatalf("request: %+v", r)
	}
	want := map[string]string{"provider": "EVN CPC", "connection": "Home", "reason": "auth_failed", "link": "https://bill.example.com/integrations"}
	if len(r.Data) != len(want) {
		t.Fatalf("data: %v", r.Data)
	}
	for k, v := range want {
		if r.Data[k] != v {
			t.Errorf("data[%s] = %q, want %q", k, r.Data[k], v)
		}
	}
	if r.IdempotencyKey == "" || !strings.Contains(r.IdempotencyKey, "c1") {
		t.Errorf("idempotency key %q", r.IdempotencyKey)
	}
}

func TestSentForActionRequiredAndCredentialsUnreadable(t *testing.T) {
	f := &fakeCourier{}
	n := New(f, nil)
	n.ConnectionFailed(context.Background(), change("action_required", "action_required"))
	n.ConnectionFailed(context.Background(), change("error", "credentials_unreadable"))
	n.Wait()
	if len(f.reqs) != 2 {
		t.Fatalf("sent %d", len(f.reqs))
	}
	got := map[string]bool{}
	for _, r := range f.reqs {
		got[r.Data["reason"]] = true
	}
	if !got["action_required"] || !got["credentials_unreadable"] {
		t.Fatalf("reasons: %v", got)
	}
}

func TestNothingWithoutAChange(t *testing.T) {
	f := &fakeCourier{}
	n := New(f, nil)
	// a second failure while the status stays error: FailConnection reports no change
	n.ConnectionFailed(context.Background(), store.StatusChange{ConnectionID: "c1", OwnerID: "u1", Status: "", Reason: "auth_failed"})
	// a retry-able failure leaves the connection active
	pu := change("active", "provider_unavailable")
	n.ConnectionFailed(context.Background(), pu)
	pu.Changed = false
	n.ConnectionFailed(context.Background(), pu)
	n.ConnectionFailed(context.Background(), store.StatusChange{})
	n.Wait()
	if len(f.reqs) != 0 {
		t.Fatalf("sent %+v", f.reqs)
	}
}

func TestNoLinkWithoutOrigin(t *testing.T) {
	f := &fakeCourier{}
	n := New(f, nil)
	ch := change("error", "auth_failed")
	ch.Label = "  "
	n.ConnectionFailed(context.Background(), ch)
	n.Wait()
	if _, ok := f.reqs[0].Data["link"]; ok {
		t.Fatalf("link without origin: %v", f.reqs[0].Data)
	}
	if f.reqs[0].Data["connection"] != "EVN CPC" {
		t.Fatalf("a blank label falls back to the provider name: %v", f.reqs[0].Data)
	}
}

func TestNoSecretInThePayload(t *testing.T) {
	f := &fakeCourier{}
	n := New(f, nil, WithOrigin("https://bill.example.com"))
	n.ConnectionFailed(context.Background(), change("error", "auth_failed"))
	n.Wait()
	allowed := map[string]bool{"provider": true, "connection": true, "reason": true, "link": true}
	for k := range f.reqs[0].Data {
		if !allowed[k] {
			t.Errorf("unexpected key %q in the payload", k)
		}
	}
}

func TestErrorIsLoggedNotReturnedAndNeverBlocks(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	f := &fakeCourier{err: errors.New("courier is down")}
	n := New(f, zap.New(core))
	n.ConnectionFailed(context.Background(), change("error", "auth_failed"))
	n.Wait()
	if logs.FilterMessage("send notification").Len() != 1 {
		t.Fatalf("logs: %v", logs.All())
	}

	// a courier that never answers: the call returns at once and the timeout frees the goroutine
	slow := &fakeCourier{wait: make(chan struct{})}
	n = New(slow, zap.NewNop(), WithTimeout(50*time.Millisecond))
	start := time.Now()
	n.ConnectionFailed(context.Background(), change("error", "auth_failed"))
	if time.Since(start) > 40*time.Millisecond {
		t.Fatal("ConnectionFailed blocked")
	}
	n.Wait()
}

func alert() store.UsageAlert {
	return store.UsageAlert{ConnectionID: "c1", OwnerID: "u1", ProviderName: "EVN CPC", Label: "Home", Month: "2026-05", ThresholdKwh: 200, TotalKwh: 212.46}
}

func TestUsageThresholdRequest(t *testing.T) {
	f := &fakeCourier{}
	n := New(f, nil, WithUsageOrigin("https://evn.example.com/"))
	n.UsageThreshold(context.Background(), alert(), nil)
	n.Wait()
	if len(f.reqs) != 1 {
		t.Fatalf("sent %d", len(f.reqs))
	}
	r := f.reqs[0]
	if r.EventType != "integration.usage_threshold" || len(r.UserIDs) != 1 || r.UserIDs[0] != "u1" || len(r.Recipients) != 0 {
		t.Fatalf("request: %+v", r)
	}
	if r.IdempotencyKey != "integration:usage:c1:2026-05:200" {
		t.Errorf("key %q", r.IdempotencyKey)
	}
	want := map[string]string{"provider": "EVN CPC", "connection": "Home", "month": "2026-05", "threshold": "200", "total": "212.5", "link": "https://evn.example.com/overview"}
	if len(r.Data) != len(want) {
		t.Fatalf("data: %v", r.Data)
	}
	for k, v := range want {
		if r.Data[k] != v {
			t.Errorf("data[%s] = %q, want %q", k, r.Data[k], v)
		}
	}
}

func TestUsageThresholdNoLinkFallbackNameAndDecimals(t *testing.T) {
	f := &fakeCourier{}
	n := New(f, nil, WithOrigin("https://bill.example.com")) // the bill origin is not the usage origin
	a := alert()
	a.Label, a.ThresholdKwh, a.TotalKwh = "  ", 150.25, 300
	n.UsageThreshold(context.Background(), a, nil)
	n.Wait()
	r := f.reqs[0]
	if _, ok := r.Data["link"]; ok {
		t.Errorf("link without an origin: %v", r.Data)
	}
	if r.Data["connection"] != "EVN CPC" || r.Data["threshold"] != "150.3" || r.Data["total"] != "300.0" {
		t.Errorf("data: %v", r.Data)
	}
	if r.IdempotencyKey != "integration:usage:c1:2026-05:150.25" {
		t.Errorf("key %q", r.IdempotencyKey)
	}
}

func TestUsageThresholdNoOwnerAndErrorsAreHarmless(t *testing.T) {
	f := &fakeCourier{err: errors.New("courier down")}
	n := New(f, nil)
	a := alert()
	a.OwnerID = ""
	n.UsageThreshold(context.Background(), a, nil)
	n.Wait()
	if len(f.reqs) != 0 {
		t.Fatal("sent without an owner")
	}
	n.UsageThreshold(context.Background(), alert(), nil) // the error is logged, nothing panics or blocks
	n.Wait()
}

func TestUsageThresholdOnFailRunsOnlyWhenTheSendFails(t *testing.T) {
	failed := 0
	down := &fakeCourier{err: errors.New("courier down")}
	n := New(down, nil)
	n.UsageThreshold(context.Background(), alert(), func() { failed++ })
	n.Wait()
	if failed != 1 {
		t.Fatalf("onFail ran %d times after a failed send", failed)
	}
	up := &fakeCourier{}
	n = New(up, nil)
	n.UsageThreshold(context.Background(), alert(), func() { failed++ })
	n.Wait()
	if failed != 1 || len(up.reqs) != 1 {
		t.Fatalf("onFail ran after a good send: %d, sent %d", failed, len(up.reqs))
	}
}

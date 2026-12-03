// Package notify tells the owner of a connection that it stopped syncing and needs them: the provider refused the login,
// the saved login cannot be read, or the provider asked for a captcha or a one-time code. integration only says what
// happened and to whom (the owner, not the other members of the workspace); courier (gocommon/notifyclient) chooses the
// channels, the language and the template and applies the preferences of the user.
//
// The status change is the dedup: store.FailConnection reports a change only when the status moves TO error or
// action_required from another status, so a connection that stays in error is told once, a retry-able failure (provider
// unavailable...) nothing, and the user who fixes it nothing. A notification carries the names of the provider and of the
// connection, the reason code and a link: never a password, a token or a response of the provider. It is best effort: it
// runs in its own goroutine under a timeout, an error is logged (the error of courier names no secret) and never fails or
// delays the sync.
package notify

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/integration/internal/store"
	"go.uber.org/zap"
)

// TypeProviderLoginFailed is the event type of courier (courier/internal/catalog/event_types.yaml, category integration).
const TypeProviderLoginFailed = "integration.provider_login_failed"

// TypeUsageThreshold is the event type sent when the consumption of the month passes a threshold the user chose.
const TypeUsageThreshold = "integration.usage_threshold"

// UsagePath is the page of the EVN web app the usage notification links to.
const UsagePath = "/overview"

// IntegrationsPath is the page of the bill app where the user fixes a connection.
const IntegrationsPath = "/integrations"

// Sender is what the notifier needs of courier: *notifyclient.Client, or a fake in tests.
type Sender interface {
	Notify(ctx context.Context, r notifyclient.Request) (notifyclient.Result, error)
}

const (
	defaultTimeout = 10 * time.Second
	maxInFlight    = 8
)

// Notifier sends the notifications of integration.
type Notifier struct {
	sender  Sender
	log     *zap.Logger
	origin  string
	usage   string
	timeout time.Duration
	now     func() time.Time
	sem     chan struct{}
	wg      sync.WaitGroup
}

// Option changes the notifier.
type Option func(*Notifier)

// WithOrigin is the web origin the link starts with (https://bill.example.com). Empty: no link.
func WithOrigin(o string) Option {
	return func(n *Notifier) { n.origin = strings.TrimRight(strings.TrimSpace(o), "/") }
}

// WithUsageOrigin is the origin of the EVN web app the usage notification links to (https://evn.example.com). Empty: no link.
func WithUsageOrigin(o string) Option {
	return func(n *Notifier) { n.usage = strings.TrimRight(strings.TrimSpace(o), "/") }
}

// WithTimeout is the time one notification may take.
func WithTimeout(d time.Duration) Option { return func(n *Notifier) { n.timeout = d } }

// WithClock replaces the clock (tests).
func WithClock(f func() time.Time) Option { return func(n *Notifier) { n.now = f } }

// New builds the notifier. A nil logger logs nothing.
func New(sender Sender, log *zap.Logger, opts ...Option) *Notifier {
	if log == nil {
		log = zap.NewNop()
	}
	n := &Notifier{sender: sender, log: log, timeout: defaultTimeout, now: time.Now, sem: make(chan struct{}, maxInFlight)}
	for _, o := range opts {
		o(n)
	}
	return n
}

// Link is the deep link of the integrations page, empty without an origin.
func (n *Notifier) Link() string {
	if n.origin == "" {
		return ""
	}
	return n.origin + IntegrationsPath
}

// Wait blocks until every notification in flight is done (shutdown, tests).
func (n *Notifier) Wait() { n.wg.Wait() }

// ConnectionFailed tells the owner of a connection whose status just changed to error or action_required. It does
// nothing for any other outcome, and returns at once: the notification is sent in the background.
func (n *Notifier) ConnectionFailed(ctx context.Context, ch store.StatusChange) {
	if !ch.Changed || ch.OwnerID == "" || (ch.Status != "error" && ch.Status != "action_required") {
		return
	}
	n.async(ctx, ch.ConnectionID, TypeProviderLoginFailed, func(ctx context.Context) error { return n.send(ctx, n.Request(ch)) })
}

// async runs one notification in the background under the timeout; an error is logged without data.
func (n *Notifier) async(ctx context.Context, connection, typ string, fn func(context.Context) error) {
	ctx = context.WithoutCancel(ctx)
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		n.sem <- struct{}{}
		defer func() { <-n.sem }()
		defer func() {
			if r := recover(); r != nil {
				n.log.Error("notification panicked", zap.String("connection", connection))
			}
		}()
		ctx, cancel := context.WithTimeout(ctx, n.timeout)
		defer cancel()
		if err := fn(ctx); err != nil {
			n.log.Warn("send notification", zap.String("connection", connection), zap.String("type", typ), zap.Error(err))
		}
	}()
}

// Request builds what courier gets for a change: the owner only, names and the reason code.
func (n *Notifier) Request(ch store.StatusChange) notifyclient.Request {
	connection := strings.TrimSpace(ch.Label)
	if connection == "" {
		connection = ch.ProviderName
	}
	data := map[string]string{"provider": ch.ProviderName, "connection": connection, "reason": ch.Reason}
	if l := n.Link(); l != "" {
		data["link"] = l
	}
	return notifyclient.Request{
		EventType: TypeProviderLoginFailed,
		// one event per change of status: the same change retried is a no-op in courier, a later change is news
		IdempotencyKey: fmt.Sprintf("integration:connection:%s:%s:%d", ch.ConnectionID, ch.Status, n.now().UnixNano()),
		UserIDs:        []string{ch.OwnerID},
		Data:           data,
	}
}

func (n *Notifier) send(ctx context.Context, r notifyclient.Request) error {
	if _, err := n.sender.Notify(ctx, r); err != nil {
		return fmt.Errorf("notify %s: %w", r.EventType, err)
	}
	return nil
}

// UsageThreshold tells the owner of a connection that the consumption of the month passed a threshold. The store hands a
// threshold over only once (store.UsageThresholds), the idempotency key makes a repeat a no-op in courier too. It returns
// at once: the notification is sent in the background. onFail (may be nil) runs when the sending failed: the caller takes the
// threshold back so that the next check hands it over again (a repeat is a no-op in courier thanks to the key).
func (n *Notifier) UsageThreshold(ctx context.Context, a store.UsageAlert, onFail func()) {
	if a.OwnerID == "" {
		return
	}
	n.async(ctx, a.ConnectionID, TypeUsageThreshold, func(ctx context.Context) error {
		err := n.send(ctx, n.UsageRequest(a))
		if err != nil && onFail != nil {
			onFail()
		}
		return err
	})
}

// UsageRequest builds what courier gets: the owner only, names and numbers.
func (n *Notifier) UsageRequest(a store.UsageAlert) notifyclient.Request {
	connection := strings.TrimSpace(a.Label)
	if connection == "" {
		connection = a.ProviderName
	}
	data := map[string]string{
		"provider": a.ProviderName, "connection": connection, "month": a.Month,
		"threshold": formatKwh(a.ThresholdKwh, false), "total": formatKwh(a.TotalKwh, true),
	}
	if n.usage != "" {
		data["link"] = n.usage + UsagePath
	}
	return notifyclient.Request{
		EventType:      TypeUsageThreshold,
		IdempotencyKey: fmt.Sprintf("integration:usage:%s:%s:%s", a.ConnectionID, a.Month, strconv.FormatFloat(a.ThresholdKwh, 'f', -1, 64)),
		UserIDs:        []string{a.OwnerID},
		Data:           data,
	}
}

// formatKwh writes kWh with at most one decimal; fixed keeps the decimal (a total: 312.0), otherwise 200 stays 200.
func formatKwh(v float64, fixed bool) string {
	s := strconv.FormatFloat(math.Round(v*10)/10, 'f', 1, 64)
	if !fixed {
		s = strings.TrimSuffix(s, ".0")
	}
	return s
}

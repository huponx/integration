package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/huponx/gocommon/netsafe"
	"github.com/huponx/integration/internal/kinds"
	"golang.org/x/net/html"
)

// The reasons of a failed run. The first two are the provider saying no; they stop the sync until the user acts.
const (
	ReasonAuthFailed     = "auth_failed"
	ReasonActionRequired = "action_required"
	// ReasonChallengeFailed: the code of the user was refused (not retried by itself: the user types another one)
	ReasonChallengeFailed = "challenge_failed"
	// the next ones are retried with a backoff
	ReasonUnavailable = "provider_unavailable"
	ReasonRejected    = "provider_rejected"
	// the next ones come from the spec or the answer: retried slowly, an administrator fixes the spec
	ReasonHostNotAllowed = "host_not_allowed"
	ReasonTooLarge       = "response_too_large"
	ReasonBadResponse    = "bad_response"
	ReasonMapping        = "mapping_failed"
	// ReasonSelector: a CSS selector of an html spec matched nothing (the page changed): an administrator fixes the spec
	ReasonSelector = "selector_no_match"
	ReasonLimit    = "limit_exceeded"
	ReasonSpec     = "spec_invalid"
)

// Error is a failed run: a stable reason and a message that never holds a secret.
type Error struct {
	Reason  string
	Message string
	// Challenge is set when the login asked for a code AND the spec says how to answer it (auth[].resume).
	Challenge *Challenge
}

// Challenge is what the worker keeps of a login that asked for a code, so the user can answer it later.
type Challenge struct {
	Step   int               // the index of the auth step that asked
	State  map[string]string // the values kept from its answer (secret: sealed by the store)
	Inputs []Field           // what the user is asked to type
}

func (e *Error) Error() string { return e.Reason + ": " + e.Message }

// Retryable is true for the failures that a later attempt can cure on its own.
func (e *Error) Retryable() bool {
	return e.Reason != ReasonAuthFailed && e.Reason != ReasonActionRequired && e.Reason != ReasonChallengeFailed
}

func fail(reason, format string, a ...any) *Error {
	return &Error{Reason: reason, Message: fmt.Sprintf(format, a...)}
}

// Limits bound a run.
type Limits struct {
	Timeout     time.Duration // one request
	MaxBody     int64         // bytes of one answer
	MaxRequests int           // calls of one run (auth + datasets)
	MaxItems    int           // items of a foreach
	MaxRecords  int           // records of a dataset run
	MaxRedirect int
}

// DefaultLimits are what the service runs with.
func DefaultLimits() Limits {
	return Limits{Timeout: 60 * time.Second, MaxBody: 4 << 20, MaxRequests: 200, MaxItems: 50, MaxRecords: 5000, MaxRedirect: 3}
}

// Engine runs specs. HTTP must be a client that does not follow redirects (netsafe.Client): the engine follows them
// itself, within the allowed hosts.
type Engine struct {
	HTTP *http.Client
	// AllowInsecure accepts http:// URLs (tests and a local fake provider; never in production).
	AllowInsecure bool
	Limits        Limits
	Now           func() time.Time
}

// New returns an engine over the public internet only.
func New(allowPrivate bool) *Engine {
	l := DefaultLimits()
	return &Engine{HTTP: netsafe.Client(l.Timeout, allowPrivate), AllowInsecure: allowPrivate, Limits: l, Now: time.Now}
}

// TraceStep is what is recorded of a call: the host and the status, never the path, the headers or the body.
type TraceStep struct {
	Step       string `json:"step"`
	Host       string `json:"host"`
	Method     string `json:"method"`
	Status     int    `json:"status"`
	Note       string `json:"note,omitempty"`
	DurationMS int64  `json:"durationMs"`
}

// Session is one run against one account: the variables (the fields of the user and what the login extracted), the
// values that must never be shown, the trace and the count of calls.
type Session struct {
	Vars    map[string]any
	secrets []string
	Trace   []TraceStep
	calls   int
	// extracted is what the login took from its answers (the token): the part of Vars that is the session of the account.
	extracted map[string]string
	// jar holds the cookies of the answers; lastPage is the last html page read (the form of formFrom comes from it).
	jar      *cookieJar
	lastPage *html.Node
}

func (s *Session) cookies() *cookieJar {
	if s.jar == nil {
		s.jar = &cookieJar{}
	}
	return s.jar
}

// Exported is the session of the account: what the login extracted and the cookies, as text (to be kept sealed and
// restored later).
func (s *Session) Exported() map[string]string {
	out := make(map[string]string, len(s.extracted)+1)
	for k, v := range s.extracted {
		out[k] = v
	}
	if !s.jar.empty() {
		out[cookiesKey] = s.jar.encode()
	}
	return out
}

// Restore puts back a session that was exported: the steps that need the token can run without logging in again.
func (s *Session) Restore(vars map[string]string) {
	for k, v := range vars {
		if k == cookiesKey {
			j, values := decodeJar(v)
			s.jar = j
			for _, c := range values {
				s.addSecret(c)
			}
			continue
		}
		s.Vars[k] = v
		s.addSecret(v)
		if s.extracted == nil {
			s.extracted = map[string]string{}
		}
		s.extracted[k] = v
	}
}

func (s *Session) take(name string, v any) {
	s.Vars[name] = v
	str, ok := v.(string)
	if !ok {
		str = toString(v)
	} else {
		s.addSecret(str)
	}
	if s.extracted == nil {
		s.extracted = map[string]string{}
	}
	s.extracted[name] = str
}

// NewSession starts a session with the values of the form. Values of the secret fields are masked everywhere.
func NewSession(spec *Spec, values map[string]string) *Session {
	s := &Session{Vars: map[string]any{}}
	secret := spec.SecretKeys()
	for k, v := range values {
		s.Vars[k] = v
		if secret[k] {
			s.addSecret(v)
		}
	}
	return s
}

func (s *Session) addSecret(v string) {
	if len(v) >= 3 {
		s.secrets = append(s.secrets, v)
	}
}

// Mask removes every secret value from text.
func (s *Session) Mask(text string) string {
	for _, v := range s.secrets {
		text = strings.ReplaceAll(text, v, "***")
	}
	return text
}

// Record is a normalized row a run produced.
type Record struct {
	Dataset     string
	Kind        string
	ExternalKey string
	Payload     map[string]any
	OccurredAt  time.Time
}

// RunResult is what a dataset run returns.
type RunResult struct {
	Records []Record
	// Skipped counts the elements that did not pass the validation of the kind; Note says why for the first one.
	Skipped int
	// Dropped counts the elements the where of the step left out.
	Dropped int
	Note    string
}

// Authenticate runs the login steps.
func (e *Engine) Authenticate(ctx context.Context, spec *Spec, s *Session) error {
	return e.authFrom(ctx, spec, s, 0)
}

func (e *Engine) authFrom(ctx context.Context, spec *Spec, s *Session, from int) error {
	for i := from; i < len(spec.Auth); i++ {
		a := spec.Auth[i]
		label := fmt.Sprintf("auth %d", i+1)
		doc, status, err := e.do(ctx, spec, s, a.Request, label)
		if err != nil {
			var ee *Error
			if errors.As(err, &ee) && (status == 400 || status == 401 || status == 403 || status == 422) && ee.Reason == ReasonRejected {
				reason := a.OnFail
				if reason == "" {
					reason = ReasonAuthFailed
				}
				return fail(reason, "the provider refused the login (HTTP %d)", status)
			}
			return err
		}
		if a.FailIf != "" && Present(doc, a.FailIf) {
			reason := a.OnFail
			if reason == "" {
				reason = ReasonAuthFailed
			}
			return fail(reason, "the provider refused the login")
		}
		if a.Challenge != "" {
			if Present(doc, a.Challenge) {
				ce := fail(ReasonActionRequired, "the provider asks for a captcha or a code")
				if a.Resume != nil {
					ch := &Challenge{Step: i, State: map[string]string{}, Inputs: a.Resume.Inputs}
					for name, p := range a.State {
						if sv, ok, _ := First(doc, p); ok && sv != nil {
							ch.State[name] = toString(sv)
							s.addSecret(ch.State[name])
						}
					}
					ce.Challenge = ch
				}
				return ce
			}
		}
		for name, p := range a.Extract {
			v, ok, err := First(doc, p)
			if err != nil {
				return fail(ReasonSpec, "%v", err)
			}
			if !ok || v == nil {
				if isHTMLDoc(doc) {
					return fail(ReasonSelector, "the login page has no %s: the selector matched nothing", name)
				}
				return fail(ReasonAuthFailed, "the login answer has no %s", name)
			}
			s.take(name, v)
		}
	}
	return nil
}

// Resume answers a challenge: the state kept from it and what the user typed go into the resume request of the step that
// asked, whose answer gives what the login would have, and the steps after it run as usual. A refused code is
// challenge_failed (the user may type another one); the session is then in s.Exported().
func (e *Engine) Resume(ctx context.Context, spec *Spec, s *Session, step int, state, inputs map[string]string) error {
	if step < 0 || step >= len(spec.Auth) || spec.Auth[step].Resume == nil {
		return fail(ReasonSpec, "the login has no resume step")
	}
	r := spec.Auth[step].Resume
	for _, in := range r.Inputs {
		v := strings.TrimSpace(inputs[in.Key])
		if v == "" && !in.Optional {
			return fail(ReasonChallengeFailed, "%s is required", in.Key)
		}
		s.Vars[in.Key] = v
		s.addSecret(v) // a code is never shown in a trace or a message, secret field or not
	}
	for k, v := range state {
		s.Vars[k] = v
		s.addSecret(v)
	}
	doc, status, err := e.do(ctx, spec, s, r.Request, fmt.Sprintf("auth %d resume", step+1))
	if err != nil {
		var ee *Error
		if errors.As(err, &ee) && (ee.Reason == ReasonAuthFailed || ee.Reason == ReasonRejected && (status == 400 || status == 422)) {
			return fail(ReasonChallengeFailed, "the provider refused the code (HTTP %d)", status)
		}
		return err
	}
	for name, p := range r.Extract {
		v, ok, err := First(doc, p)
		if err != nil {
			return fail(ReasonSpec, "%v", err)
		}
		if !ok || v == nil {
			if isHTMLDoc(doc) {
				return fail(ReasonSelector, "the page has no %s: the selector matched nothing", name)
			}
			return fail(ReasonChallengeFailed, "the answer has no %s", name)
		}
		s.take(name, v)
	}
	return e.authFrom(ctx, spec, s, step+1)
}

func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true" || t == "1"
	case json.Number:
		f, _ := t.Float64()
		return f != 0
	}
	return false
}

// Window is the range of {{from}} and {{to}} of a run (YYYY-MM-DD).
type DateRange struct{ From, To time.Time }

// RangeFor computes the window of a run: lastTo is the end of the previous successful run (zero on the first one).
func (e *Engine) RangeFor(d Dataset, lastTo time.Time) DateRange {
	now := e.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	back, overlap := 0, 7
	if d.Window != nil {
		back = d.Window.BackfillDays
		if d.Window.OverlapDays > 0 {
			overlap = d.Window.OverlapDays
		}
	}
	from := today.AddDate(0, 0, -back)
	if !lastTo.IsZero() {
		if f := lastTo.AddDate(0, 0, -overlap); f.After(from) {
			from = f
		}
	}
	return DateRange{From: from, To: today}
}

// RunDataset runs the steps of a dataset and returns the normalized records.
func (e *Engine) RunDataset(ctx context.Context, spec *Spec, d Dataset, s *Session, rng DateRange) (*RunResult, error) {
	k, ok := kinds.Get(d.Kind)
	if !ok {
		return nil, fail(ReasonSpec, "unknown kind %s", d.Kind)
	}
	vars := map[string]any{}
	for kk, v := range s.Vars {
		vars[kk] = v
	}
	vars["from"] = rng.From.Format("2006-01-02")
	vars["to"] = rng.To.Format("2006-01-02")
	res := &RunResult{}
	unmatched := map[string]int{} // field of an html map -> elements where its selector matched nothing
	index := map[string]int{}
	var prev any
	for si, st := range d.Steps {
		label := fmt.Sprintf("%s step %d", d.ID, si+1)
		type unit struct{ vars map[string]any }
		units := []unit{{vars: vars}}
		if st.Foreach != "" {
			items, err := Select(prev, st.Foreach)
			if err != nil {
				return nil, fail(ReasonSpec, "%v", err)
			}
			if len(items) > e.Limits.MaxItems {
				return nil, fail(ReasonLimit, "%s: %d items, at most %d", label, len(items), e.Limits.MaxItems)
			}
			units = units[:0]
			for _, it := range items {
				v := map[string]any{}
				for kk, vv := range vars {
					v[kk] = vv
				}
				v["item"] = it
				units = append(units, unit{vars: v})
			}
		}
		var last any
		for _, u := range units {
			doc, _, err := e.doWith(ctx, spec, s, st.Request, label, u.vars)
			if err != nil {
				if st.Optional && ctx.Err() == nil {
					s.Trace = append(s.Trace, TraceStep{Step: label, Note: "skipped (optional): " + s.Mask(err.Error())})
					continue
				}
				return nil, err
			}
			last = doc
			for name, p := range st.Save {
				if v, ok, err := First(doc, p); err == nil && ok {
					vars[name] = v
					u.vars[name] = v
				}
			}
			if st.List == "" {
				continue
			}
			elems, err := Select(doc, st.List)
			if err != nil {
				return nil, fail(ReasonSpec, "%v", err)
			}
			if len(elems) == 0 && isHTMLDoc(doc) {
				// a month without bills or a page that changed: the run cannot tell, the trace says it
				s.Trace = append(s.Trace, TraceStep{Step: label, Note: "list: the selector matched nothing"})
			}
			for _, el := range elems {
				if len(res.Records) >= e.Limits.MaxRecords {
					return nil, fail(ReasonLimit, "more than %d records in one run", e.Limits.MaxRecords)
				}
				if st.Where != "" {
					keep, err := EvalExpr(st.Where, el, u.vars)
					if err == nil && !truthy(keep) {
						res.Dropped++
						continue
					}
					if err != nil {
						res.Skipped++
						if res.Note == "" {
							res.Note = s.Mask(fmt.Sprintf("where: %v", err))
						}
						continue
					}
				}
				mapped := map[string]any{}
				var merr error
				for field, expr := range st.Map {
					v, missed, err := evalExprMissed(expr, el, u.vars)
					if missed {
						unmatched[field]++
					}
					if err != nil {
						merr = fmt.Errorf("%s: %w", field, err)
						break
					}
					mapped[field] = v
				}
				if merr == nil && st.Items != nil {
					mapped["items"], merr = e.itemsOf(ctx, spec, s, st.Items, el, u.vars, label)
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
				}
				var n kinds.Normalized
				if merr == nil {
					n, merr = k.Normalize(mapped)
				}
				if merr != nil {
					res.Skipped++
					if res.Note == "" {
						res.Note = s.Mask(merr.Error())
					}
					continue
				}
				if i, dup := index[n.ExternalKey]; dup {
					if d.Combine == "sum" {
						combine(&res.Records[i], n, k)
					} else {
						res.Records[i].Payload, res.Records[i].OccurredAt = n.Payload, n.OccurredAt
					}
					continue
				}
				index[n.ExternalKey] = len(res.Records)
				res.Records = append(res.Records, Record{Dataset: d.ID, Kind: d.Kind, ExternalKey: n.ExternalKey, Payload: n.Payload, OccurredAt: n.OccurredAt})
			}
		}
		prev = last
	}
	if len(res.Records) == 0 && res.Skipped > 0 {
		if len(unmatched) > 0 {
			names := make([]string, 0, len(unmatched))
			for f := range unmatched {
				names = append(names, f)
			}
			sort.Strings(names)
			return nil, fail(ReasonSelector, "the selector of %s matched nothing (%d elements skipped: %s)", strings.Join(names, ", "), res.Skipped, res.Note)
		}
		return nil, fail(ReasonMapping, "none of the %d elements could be mapped (%s)", res.Skipped, res.Note)
	}
	return res, nil
}

func combine(into *Record, n kinds.Normalized, k *kinds.Kind) {
	for _, f := range k.Numeric {
		a, aok := into.Payload[f]
		b, bok := n.Payload[f]
		switch {
		case aok && bok:
			switch av := a.(type) {
			case float64:
				into.Payload[f] = av + b.(float64)
			case int64:
				into.Payload[f] = av + b.(int64)
			}
		case bok:
			into.Payload[f] = b
		}
	}
}

func (e *Engine) do(ctx context.Context, spec *Spec, s *Session, r Request, label string) (any, int, error) {
	return e.doWith(ctx, spec, s, r, label, s.Vars)
}

// doWith makes one call: render, check the host, send (with the cookies of the session), follow the redirects inside
// the allowed hosts, read at most MaxBody, decode the JSON or parse the page.
func (e *Engine) doWith(ctx context.Context, spec *Spec, s *Session, r Request, label string, vars map[string]any) (any, int, error) {
	if s.calls++; s.calls > e.Limits.MaxRequests {
		return nil, 0, fail(ReasonLimit, "more than %d calls in one run", e.Limits.MaxRequests)
	}
	method := r.Method
	if method == "" {
		method = "GET"
	}
	rawURL, err := renderURL(r.URL, vars)
	if err != nil {
		return nil, 0, fail(ReasonSpec, "%s: %v", label, err)
	}
	var body []byte
	page := r.isHTML()
	headers := http.Header{"Accept": {"application/json"}, "User-Agent": {"huponx-integration"}}
	if page {
		headers.Set("Accept", "text/html,application/xhtml+xml")
	}
	switch {
	case r.JSON != nil:
		v, err := renderJSON(r.JSON, vars)
		if err != nil {
			return nil, 0, fail(ReasonSpec, "%s: %v", label, err)
		}
		body, _ = json.Marshal(v)
		headers.Set("Content-Type", "application/json")
	case len(r.Form) > 0 || r.FormFrom != "":
		f := url.Values{}
		if r.FormFrom != "" {
			hidden, err := hiddenInputs(s.lastPage, r.FormFrom)
			if err != nil {
				return nil, 0, fail(ReasonSelector, "%s: %v", label, err)
			}
			for k, v := range hidden {
				f.Set(k, v)
			}
		}
		for k, v := range r.Form {
			out, err := renderString(v, vars, nil)
			if err != nil {
				return nil, 0, fail(ReasonSpec, "%s: %v", label, err)
			}
			f.Set(k, out)
		}
		body = []byte(f.Encode())
		headers.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range r.Headers {
		if strings.EqualFold(k, "host") {
			continue
		}
		out, err := renderString(v, vars, nil)
		if err != nil {
			return nil, 0, fail(ReasonSpec, "%s: %v", label, err)
		}
		headers.Set(k, out)
	}

	cur := rawURL
	for hop := 0; ; hop++ {
		u, err := url.Parse(cur)
		if err != nil || u.Host == "" {
			return nil, 0, fail(ReasonSpec, "%s: bad url", label)
		}
		if u.Scheme != "https" && !(u.Scheme == "http" && (e.AllowInsecure || spec.httpAllowed(u.Host))) {
			return nil, 0, fail(ReasonHostNotAllowed, "%s: only https is allowed", label)
		}
		if !spec.hostAllowed(u.Host) {
			return nil, 0, fail(ReasonHostNotAllowed, "%s: host %s is not in allowedHosts", label, u.Host)
		}
		req, err := http.NewRequestWithContext(ctx, method, cur, bytes.NewReader(body))
		if err != nil {
			return nil, 0, fail(ReasonSpec, "%s: bad request", label)
		}
		req.Header = headers.Clone()
		if c := s.cookies().header(u.Host, u.Scheme == "https"); c != "" {
			if have := req.Header.Get("Cookie"); have != "" {
				c = have + "; " + c
			}
			req.Header.Set("Cookie", c)
		}
		start := time.Now()
		resp, err := e.HTTP.Do(req)
		ts := TraceStep{Step: label, Host: u.Host, Method: method, DurationMS: time.Since(start).Milliseconds()}
		if err != nil {
			ts.Note = "network error"
			s.Trace = append(s.Trace, ts)
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			return nil, 0, fail(ReasonUnavailable, "%s: %s", label, s.Mask(netsafe.Scrub(err).Error()))
		}
		ts.Status = resp.StatusCode
		for _, c := range s.cookies().store(u.Host, resp.Cookies(), e.Now()) {
			s.addSecret(c)
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.Header.Get("Location") != "" {
			loc := resp.Header.Get("Location")
			resp.Body.Close()
			ts.Note = "redirect"
			s.Trace = append(s.Trace, ts)
			// a form of a page is answered by a redirect to the next page: that one is read with a GET
			toGet := page && method == "POST" && (resp.StatusCode == 301 || resp.StatusCode == 302 || resp.StatusCode == 303)
			if (method != "GET" && !toGet) || hop >= e.Limits.MaxRedirect {
				return nil, resp.StatusCode, fail(ReasonRejected, "%s: redirect not followed", label)
			}
			if toGet {
				method, body = "GET", nil
				headers.Del("Content-Type")
			}
			next, err := u.Parse(loc)
			if err != nil {
				return nil, resp.StatusCode, fail(ReasonBadResponse, "%s: bad redirect", label)
			}
			cur = next.String()
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, e.Limits.MaxBody+1))
		resp.Body.Close()
		if err != nil {
			s.Trace = append(s.Trace, ts)
			return nil, resp.StatusCode, fail(ReasonUnavailable, "%s: reading the answer failed", label)
		}
		if int64(len(data)) > e.Limits.MaxBody {
			ts.Note = "too large"
			s.Trace = append(s.Trace, ts)
			return nil, resp.StatusCode, fail(ReasonTooLarge, "%s: the answer is larger than %d bytes", label, e.Limits.MaxBody)
		}
		s.Trace = append(s.Trace, ts)
		switch {
		case resp.StatusCode == 401 || resp.StatusCode == 403:
			return nil, resp.StatusCode, fail(ReasonAuthFailed, "%s: HTTP %d", label, resp.StatusCode)
		case resp.StatusCode == 429 || resp.StatusCode >= 500:
			return nil, resp.StatusCode, fail(ReasonUnavailable, "%s: HTTP %d", label, resp.StatusCode)
		case resp.StatusCode >= 400:
			return nil, resp.StatusCode, fail(ReasonRejected, "%s: HTTP %d", label, resp.StatusCode)
		}
		if page {
			doc, err := parseHTML(data, resp.Header.Get("Content-Type"))
			if err != nil {
				return nil, resp.StatusCode, fail(ReasonBadResponse, "%s: the answer is not a page", label)
			}
			s.lastPage = doc
			return doc, resp.StatusCode, nil
		}
		if len(bytes.TrimSpace(data)) == 0 {
			return nil, resp.StatusCode, nil
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		var doc any
		if err := dec.Decode(&doc); err != nil {
			return nil, resp.StatusCode, fail(ReasonBadResponse, "%s: the answer is not JSON", label)
		}
		return doc, resp.StatusCode, nil
	}
}

func renderJSON(v any, vars map[string]any) (any, error) {
	switch t := v.(type) {
	case string:
		return renderValue(t, vars)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			r, err := renderJSON(e, vars)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			r, err := renderJSON(e, vars)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	}
	return v, nil
}

// itemsOf reads the lines of an invoice: from its element, or from the answer of the items request. A failing request
// only costs the invoice its lines, never the invoice or the run (a cancelled ctx is the caller's to report).
func (e *Engine) itemsOf(ctx context.Context, spec *Spec, s *Session, m *ItemsMap, el any, vars map[string]any, label string) ([]any, error) {
	if m.Request == nil {
		return e.mapItems(m, el, vars)
	}
	v := make(map[string]any, len(vars)+1)
	for k, x := range vars {
		v[k] = x
	}
	v["item"] = el
	doc, _, err := e.doWith(ctx, spec, s, *m.Request, label+" items", v)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		s.Trace = append(s.Trace, TraceStep{Step: label + " items", Note: "items skipped: " + s.Mask(err.Error())})
		return nil, nil
	}
	return e.mapItems(m, doc, vars)
}

// mapItems reads the lines of an invoice from doc, the invoice element or the answer of its items request (the lines of
// another invoice never mix in).
func (e *Engine) mapItems(m *ItemsMap, doc any, vars map[string]any) ([]any, error) {
	lines, err := Select(doc, m.List)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(lines))
	for _, line := range lines {
		item := map[string]any{}
		for field, expr := range m.Map {
			v, err := EvalExpr(expr, line, vars)
			if err != nil {
				return nil, fmt.Errorf("items.%s: %w", field, err)
			}
			item[field] = v
		}
		out = append(out, item)
	}
	return out, nil
}

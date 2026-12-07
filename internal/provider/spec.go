// Package provider is the engine that runs a provider spec: log in over HTTP, call the JSON endpoints (or read the HTML pages), map the answers
// into the records of a kind. The spec is data an administrator edits; the engine is the only code that talks to the
// provider, so the limits (hosts, sizes, time, counts) and the masking of secrets are enforced here, once.
package provider

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/huponx/integration/internal/kinds"
)

// Spec is the definition of a provider.
type Spec struct {
	// Category says what the provider is about (electricity, water, internet...): the apps list the providers of their own
	// category only. Optional; lower case letters, digits and underscores.
	Category string `json:"category,omitempty"`
	// AllowedHosts: the engine refuses any other host, redirects included.
	AllowedHosts []string `json:"allowedHosts"`
	// InsecureHosts are hosts of AllowedHosts that may be called over http:// (a provider whose certificate does not
	// match its name: the credentials then cross the network in the clear). Private addresses stay refused.
	InsecureHosts []string  `json:"insecureHosts,omitempty"`
	Fields        []Field   `json:"fields"`
	Auth          []Auth    `json:"auth"`
	Datasets      []Dataset `json:"datasets"`
}

// Field is one input of the form the user fills.
type Field struct {
	Key      string `json:"key"`
	Label    string `json:"label,omitempty"`
	Secret   bool   `json:"secret,omitempty"`
	Optional bool   `json:"optional,omitempty"`
}

// Request is one HTTP call; every string may hold {{variables}}.
type Request struct {
	Method  string            `json:"method,omitempty"` // GET (default) or POST
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
	JSON    any               `json:"json,omitempty"`
	Form    map[string]string `json:"form,omitempty"`
	// Response is what the provider answers: json (default) or html, a page read with CSS selectors (htmlpath.go). The
	// cookies of the answers are kept for the next calls of the run.
	Response string `json:"response,omitempty"`
	// FormFrom is a CSS selector of a form of the last page read: its hidden inputs (__VIEWSTATE, a CSRF token) are sent
	// with the request, and Form overrides them.
	FormFrom string `json:"formFrom,omitempty"`
}

func (r Request) isHTML() bool { return r.Response == "html" }

// checkPathFor reads a path the way the answer it is applied to is read.
func checkPathFor(p string, html bool) error {
	if html {
		return CheckPathHTML(p)
	}
	return CheckPath(p)
}

// Auth is a login step: the variables it extracts (a token) are available to the steps after it.
type Auth struct {
	Request Request           `json:"request"`
	Extract map[string]string `json:"extract,omitempty"`
	// Challenge is a path that, when truthy in the answer, means the provider asks for a captcha or an OTP.
	Challenge string `json:"challenge,omitempty"`
	// FailIf is a path that, when it selects something (truthy in JSON, any match in a page), means the provider refused the
	// credentials: a page that answers 200 with an error message needs it. The reason is OnFail.
	FailIf string `json:"failIf,omitempty"`
	// OnFail is the reason of a refusal: auth_failed (default) or action_required.
	OnFail string `json:"onFail,omitempty"`
	// State keeps values of the challenge answer (a captcha token, a session id) for the resume: name -> $.path.
	State map[string]string `json:"state,omitempty"`
	// Resume says how the user answers the challenge. Without it a challenge only says "act on the provider's site".
	Resume *Resume `json:"resume,omitempty"`
}

// Resume is the second half of a login that asked for a code: the user types Inputs, then Request is sent with them
// ({{key}}) and with the State kept from the challenge; Extract takes what the login would have (the token). The steps
// after the challenged one then run as usual.
type Resume struct {
	Inputs  []Field           `json:"inputs"`
	Request Request           `json:"request"`
	Extract map[string]string `json:"extract,omitempty"`
}

// Dataset is one stream of records of a kind.
type Dataset struct {
	ID      string  `json:"id"`
	Kind    string  `json:"kind"`
	Every   string  `json:"every"`
	Window  *Window `json:"window,omitempty"`
	Steps   []Step  `json:"steps"`
	Combine string  `json:"combine,omitempty"` // "sum": records of a run with one key add up
	// KeepFirst names payload fields (issuedOn, dueOn...) that keep the value of the first run that saw the record: for a
	// provider that gives no date, {{to}} (the day of the run) says when the record was found and must not move later.
	KeepFirst []string `json:"keepFirst,omitempty"`
}

// Window is the range of {{from}} and {{to}}: the first run goes back BackfillDays, later runs OverlapDays.
type Window struct {
	BackfillDays int `json:"backfillDays"`
	OverlapDays  int `json:"overlapDays,omitempty"`
}

// Step is a call and what to do with its answer.
type Step struct {
	Request Request `json:"request"`
	// Foreach selects the items of the previous answer; the step runs once per item with {{item.x}}.
	Foreach string `json:"foreach,omitempty"`
	// Optional: a failure of this step (of one item) is skipped instead of failing the run.
	Optional bool `json:"optional,omitempty"`
	// Save keeps values of the answer as variables for the next steps.
	Save map[string]string `json:"save,omitempty"`
	// List selects the elements that become records, Map says how (field of the kind -> expression).
	List string            `json:"list,omitempty"`
	Map  map[string]string `json:"map,omitempty"`
	// Where is an expression read on each element of List: a falsy answer drops the element (no record, not an error).
	Where string `json:"where,omitempty"`
	// Items maps the lines of an invoice: List selects them in each element (a path relative to the element), or in the answer of Request when it is set and Map says
	// how each becomes {name, unitAmountMinor, quantity}. Only for the kind invoice.
	Items *ItemsMap `json:"items,omitempty"`
}

// ItemsMap is how the lines of an invoice are read from the element that became the invoice, or, with Request, from
// the answer of a request made for that invoice ({{item.x}} in it is the element).
type ItemsMap struct {
	Request *Request          `json:"request,omitempty"`
	List    string            `json:"list"`
	Map     map[string]string `json:"map"`
}

// The limits of a spec.
const (
	MaxAuthSteps  = 5
	MaxSteps      = 10
	MaxDatasets   = 10
	MaxFields     = 10
	MinEvery      = 15 * time.Minute // a provider is not asked more often than that, whatever the spec says
	MaxEvery      = 30 * 24 * time.Hour
	MaxBackfill   = 800
	MaxSpecBytes  = 64 << 10
	reservedNames = "from to cursor item"
)

var (
	keyRe      = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,31}$`)
	idRe       = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	categoryRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	hostRe     = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:\d{1,5})?$`)
)

// ParseSpec decodes and validates a spec.
func ParseSpec(raw []byte) (*Spec, error) {
	if len(raw) > MaxSpecBytes {
		return nil, fmt.Errorf("spec is larger than %d bytes", MaxSpecBytes)
	}
	var s Spec
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("spec: %w", err)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

// Validate checks the spec without calling anything.
func (s *Spec) Validate() error {
	s.Category = strings.TrimSpace(s.Category)
	if s.Category != "" && !categoryRe.MatchString(s.Category) {
		return fmt.Errorf("category: lower case letters, digits and underscores, at most 32 characters")
	}
	if len(s.AllowedHosts) == 0 {
		return fmt.Errorf("allowedHosts is empty")
	}
	for i, h := range s.AllowedHosts {
		s.AllowedHosts[i] = strings.ToLower(strings.TrimSpace(h))
		if !hostRe.MatchString(s.AllowedHosts[i]) {
			return fmt.Errorf("allowedHosts[%d]: not a host name", i)
		}
	}
	for i, h := range s.InsecureHosts {
		s.InsecureHosts[i] = strings.ToLower(strings.TrimSpace(h))
		if !s.hostAllowed(s.InsecureHosts[i]) {
			return fmt.Errorf("insecureHosts[%d]: not in allowedHosts", i)
		}
	}
	if len(s.Fields) > MaxFields {
		return fmt.Errorf("at most %d fields", MaxFields)
	}
	seen := map[string]bool{}
	for _, f := range s.Fields {
		if !keyRe.MatchString(f.Key) || strings.Contains(" "+reservedNames+" ", " "+f.Key+" ") {
			return fmt.Errorf("field %q: invalid key", f.Key)
		}
		if seen[f.Key] {
			return fmt.Errorf("field %q is repeated", f.Key)
		}
		seen[f.Key] = true
	}
	if len(s.Auth) > MaxAuthSteps {
		return fmt.Errorf("at most %d auth steps", MaxAuthSteps)
	}
	for i, a := range s.Auth {
		if err := s.checkRequest(a.Request); err != nil {
			return fmt.Errorf("auth[%d]: %w", i, err)
		}
		page := a.Request.isHTML()
		for k, p := range a.Extract {
			if !keyRe.MatchString(k) || strings.Contains(" "+reservedNames+" ", " "+k+" ") {
				return fmt.Errorf("auth[%d]: extract name %q", i, k)
			}
			if err := checkPathFor(p, page); err != nil {
				return fmt.Errorf("auth[%d]: %w", i, err)
			}
		}
		if a.Challenge != "" {
			if err := checkPathFor(a.Challenge, page); err != nil {
				return fmt.Errorf("auth[%d]: %w", i, err)
			}
		}
		if a.FailIf != "" {
			if err := checkPathFor(a.FailIf, page); err != nil {
				return fmt.Errorf("auth[%d]: failIf: %w", i, err)
			}
		}
		if a.OnFail != "" && a.OnFail != ReasonAuthFailed && a.OnFail != ReasonActionRequired {
			return fmt.Errorf("auth[%d]: onFail must be auth_failed or action_required", i)
		}
		for k, p := range a.State {
			if !keyRe.MatchString(k) || strings.Contains(" "+reservedNames+" ", " "+k+" ") {
				return fmt.Errorf("auth[%d]: state name %q", i, k)
			}
			if err := checkPathFor(p, page); err != nil {
				return fmt.Errorf("auth[%d]: %w", i, err)
			}
		}
		if a.Resume != nil {
			if err := s.checkResume(i, a, seen); err != nil {
				return err
			}
		}
	}
	if len(s.Datasets) == 0 || len(s.Datasets) > MaxDatasets {
		return fmt.Errorf("a spec needs 1 to %d datasets", MaxDatasets)
	}
	ids := map[string]bool{}
	for _, d := range s.Datasets {
		if err := s.checkDataset(d); err != nil {
			return fmt.Errorf("dataset %q: %w", d.ID, err)
		}
		if ids[d.ID] {
			return fmt.Errorf("dataset %q is repeated", d.ID)
		}
		ids[d.ID] = true
	}
	return nil
}

func (s *Spec) checkResume(i int, a Auth, formKeys map[string]bool) error {
	r := a.Resume
	if a.Challenge == "" {
		return fmt.Errorf("auth[%d]: resume needs challenge", i)
	}
	if len(r.Inputs) == 0 || len(r.Inputs) > 3 {
		return fmt.Errorf("auth[%d]: resume needs 1 to 3 inputs", i)
	}
	names := map[string]bool{}
	for k := range a.State {
		names[k] = true
	}
	for _, in := range r.Inputs {
		if !keyRe.MatchString(in.Key) || strings.Contains(" "+reservedNames+" ", " "+in.Key+" ") || formKeys[in.Key] || names[in.Key] {
			return fmt.Errorf("auth[%d]: resume input %q: invalid or already used key", i, in.Key)
		}
		names[in.Key] = true
	}
	if err := s.checkRequest(r.Request); err != nil {
		return fmt.Errorf("auth[%d] resume: %w", i, err)
	}
	for k, p := range r.Extract {
		if !keyRe.MatchString(k) || strings.Contains(" "+reservedNames+" ", " "+k+" ") {
			return fmt.Errorf("auth[%d] resume: extract name %q", i, k)
		}
		if err := checkPathFor(p, r.Request.isHTML()); err != nil {
			return fmt.Errorf("auth[%d] resume: %w", i, err)
		}
	}
	return nil
}

func (s *Spec) checkDataset(d Dataset) error {
	if !idRe.MatchString(d.ID) {
		return fmt.Errorf("invalid id")
	}
	k, ok := kinds.Get(d.Kind)
	if !ok {
		return fmt.Errorf("unknown kind %q (known: %s)", d.Kind, strings.Join(kinds.Names(), ", "))
	}
	if _, err := d.Interval(); err != nil {
		return err
	}
	if d.Window != nil && (d.Window.BackfillDays < 0 || d.Window.BackfillDays > MaxBackfill || d.Window.OverlapDays < 0 || d.Window.OverlapDays > MaxBackfill) {
		return fmt.Errorf("window days must be 0 to %d", MaxBackfill)
	}
	if d.Combine != "" && d.Combine != "sum" {
		return fmt.Errorf("combine must be sum")
	}
	if len(d.KeepFirst) > 10 {
		return fmt.Errorf("keepFirst: at most 10 fields")
	}
	for _, f := range d.KeepFirst {
		if !keyRe.MatchString(f) {
			return fmt.Errorf("keepFirst: invalid field %q", f)
		}
	}
	if len(d.Steps) == 0 || len(d.Steps) > MaxSteps {
		return fmt.Errorf("a dataset needs 1 to %d steps", MaxSteps)
	}
	mapped := false
	for i, st := range d.Steps {
		if err := s.checkRequest(st.Request); err != nil {
			return fmt.Errorf("step %d: %w", i+1, err)
		}
		page := st.Request.isHTML()
		if st.Foreach != "" {
			if i == 0 {
				return fmt.Errorf("step 1: foreach needs a previous step")
			}
			if err := checkPathFor(st.Foreach, d.Steps[i-1].Request.isHTML()); err != nil {
				return fmt.Errorf("step %d: %w", i+1, err)
			}
		}
		for n, p := range st.Save {
			if !keyRe.MatchString(n) || strings.Contains(" "+reservedNames+" ", " "+n+" ") {
				return fmt.Errorf("step %d: save name %q", i+1, n)
			}
			if err := checkPathFor(p, page); err != nil {
				return fmt.Errorf("step %d: %w", i+1, err)
			}
		}
		if st.List != "" || len(st.Map) > 0 {
			if st.List == "" || len(st.Map) == 0 {
				return fmt.Errorf("step %d: list and map go together", i+1)
			}
			if err := checkPathFor(st.List, page); err != nil {
				return fmt.Errorf("step %d: %w", i+1, err)
			}
			if st.Where != "" {
				if err := checkExprFor(st.Where, page); err != nil {
					return fmt.Errorf("step %d: where: %w", i+1, err)
				}
			}
			allowed := map[string]bool{}
			for _, f := range k.Fields {
				allowed[f] = true
			}
			for f, e := range st.Map {
				if !allowed[f] {
					return fmt.Errorf("step %d: %q is not a field of %s", i+1, f, d.Kind)
				}
				if err := checkExprFor(e, page); err != nil {
					return fmt.Errorf("step %d: map.%s: %w", i+1, f, err)
				}
			}
			for _, f := range k.Required {
				if _, ok := st.Map[f]; !ok {
					return fmt.Errorf("step %d: map is missing %s", i+1, f)
				}
			}
			mapped = true
		}
		if st.Items != nil {
			if d.Kind != "invoice" {
				return fmt.Errorf("step %d: items belong to the kind invoice", i+1)
			}
			if st.List == "" {
				return fmt.Errorf("step %d: items need the list and map of the invoice", i+1)
			}
			if _, set := st.Map["items"]; set {
				return fmt.Errorf("step %d: items are mapped by `items`, not by map.items", i+1)
			}
			itemsPage := page // the lines are read in the element, or in the answer of the items request
			if st.Items.Request != nil {
				if err := s.checkRequest(*st.Items.Request); err != nil {
					return fmt.Errorf("step %d: items request: %w", i+1, err)
				}
				itemsPage = st.Items.Request.isHTML()
			}
			if err := checkPathFor(st.Items.List, itemsPage); err != nil {
				return fmt.Errorf("step %d: items: %w", i+1, err)
			}
			for f, e := range st.Items.Map {
				if f != "name" && f != "unitAmountMinor" && f != "quantity" {
					return fmt.Errorf("step %d: items.map: %q is not name, unitAmountMinor or quantity", i+1, f)
				}
				if err := checkExprFor(e, itemsPage); err != nil {
					return fmt.Errorf("step %d: items.map.%s: %w", i+1, f, err)
				}
			}
			for _, f := range []string{"name", "unitAmountMinor"} {
				if _, ok := st.Items.Map[f]; !ok {
					return fmt.Errorf("step %d: items.map is missing %s", i+1, f)
				}
			}
		}
	}
	if !mapped {
		return fmt.Errorf("no step has list and map")
	}
	return nil
}

// Interval is the time between two syncs of the dataset.
func (d Dataset) Interval() (time.Duration, error) {
	e, err := time.ParseDuration(d.Every)
	if err != nil || e < MinEvery || e > MaxEvery {
		return 0, fmt.Errorf("every must be a duration between 15m and 720h, like 6h")
	}
	return e, nil
}

// checkRequest requires the URL to start with a literal https://<allowed host>: a host that comes from a variable
// would let a value of the user aim the engine anywhere.
func (s *Spec) checkRequest(r Request) error {
	if r.Method != "" && r.Method != "GET" && r.Method != "POST" {
		return fmt.Errorf("method must be GET or POST")
	}
	if r.Response != "" && r.Response != "json" && r.Response != "html" {
		return fmt.Errorf("response must be json or html")
	}
	if r.Method != "POST" && (r.JSON != nil || len(r.Form) > 0 || r.FormFrom != "") {
		return fmt.Errorf("a body needs method POST")
	}
	if r.JSON != nil && (len(r.Form) > 0 || r.FormFrom != "") {
		return fmt.Errorf("json and form are exclusive")
	}
	if r.FormFrom != "" {
		if err := CheckSelector(r.FormFrom); err != nil {
			return fmt.Errorf("formFrom: %w", err)
		}
	}
	if !strings.HasPrefix(r.URL, "https://") && !strings.HasPrefix(r.URL, "http://") {
		return fmt.Errorf("url must start with https://<allowed host>")
	}
	rest := r.URL[strings.Index(r.URL, "://")+3:]
	host := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		host = rest[:i]
	}
	if strings.Contains(host, "{{") || strings.Contains(host, "@") {
		return fmt.Errorf("the host of the url must be literal")
	}
	if !s.hostAllowed(host) {
		return fmt.Errorf("host %q is not in allowedHosts", host)
	}
	if _, err := url.Parse(strings.ReplaceAll(strings.ReplaceAll(r.URL, "{{", "x"), "}}", "x")); err != nil {
		return fmt.Errorf("url: %w", err)
	}
	for _, v := range collectStrings(r) {
		if err := checkTemplate(v); err != nil {
			return err
		}
	}
	return nil
}

func (s *Spec) hostAllowed(host string) bool {
	host = strings.ToLower(host)
	for _, h := range s.AllowedHosts {
		if h == host {
			return true
		}
	}
	return false
}

// httpAllowed says whether http:// may be used for the host (the engine allows it everywhere in local development).
func (s *Spec) httpAllowed(host string) bool {
	host = strings.ToLower(host)
	for _, h := range s.InsecureHosts {
		if h == host {
			return true
		}
	}
	return false
}

func collectStrings(r Request) []string {
	out := []string{r.URL}
	for _, v := range r.Headers {
		out = append(out, v)
	}
	for _, v := range r.Form {
		out = append(out, v)
	}
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			out = append(out, t)
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(r.JSON)
	return out
}

// Kinds lists the kinds the spec produces.
func (s *Spec) Kinds() []string {
	seen := map[string]bool{}
	var out []string
	for _, d := range s.Datasets {
		if !seen[d.Kind] {
			seen[d.Kind] = true
			out = append(out, d.Kind)
		}
	}
	return out
}

// Dataset finds one by id.
func (s *Spec) Dataset(id string) (Dataset, bool) {
	for _, d := range s.Datasets {
		if d.ID == id {
			return d, true
		}
	}
	return Dataset{}, false
}

// SecretKeys are the keys of the secret fields.
func (s *Spec) SecretKeys() map[string]bool {
	m := map[string]bool{}
	for _, f := range s.Fields {
		if f.Secret {
			m[f.Key] = true
		}
	}
	return m
}

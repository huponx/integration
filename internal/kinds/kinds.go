// Package kinds is the registry of the normalized record types. A provider spec maps whatever the provider sends into the
// fields of a kind; Normalize checks them (types, ranges, defaults) and derives the external key and the time the record
// is about. A new kind is one entry in `registry`: the service, the store and the worker do not know the kinds.
//
//	invoice: externalKey, name, period, amountMinor, currency, issuedOn, dueOn, paid, paidOn (optional), url, items
//	usage:   meterId, granularity (hour|day|month), periodStart, quantity, unit, costMinor, average
package kinds

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Normalized is a record after validation.
type Normalized struct {
	ExternalKey string
	Payload     map[string]any
	// OccurredAt is what the record is about (the issue date of an invoice, the start of a usage period).
	OccurredAt time.Time
}

// Kind describes one record type.
type Kind struct {
	Name string
	// Fields are the keys a spec may map; Required are the ones that must be present after the mapping.
	Fields   []string
	Required []string
	// Numeric lists the payload fields that add up when two records of a run share a key (combine: "sum").
	Numeric   []string
	normalize func(in map[string]any) (Normalized, error)
}

// Normalize validates the mapped fields. The error names a field and a rule, never a value (values may be personal).
func (k *Kind) Normalize(in map[string]any) (Normalized, error) { return k.normalize(in) }

var registry = map[string]*Kind{}

func register(k *Kind) { registry[k.Name] = k }

// Get returns the kind of that name.
func Get(name string) (*Kind, bool) { k, ok := registry[name]; return k, ok }

// Names lists the kinds, sorted.
func Names() []string {
	out := make([]string, 0, len(registry))
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// FieldError is a mapped field that breaks a rule.
type FieldError struct{ Field, Rule string }

func (e *FieldError) Error() string { return fmt.Sprintf("field %s: %s", e.Field, e.Rule) }

func bad(field, rule string) error { return &FieldError{Field: field, Rule: rule} }

// ---- helpers ----

func str(in map[string]any, key string) (string, bool) {
	v, ok := in[key]
	if !ok || v == nil {
		return "", false
	}
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t), true
	case json.Number:
		return t.String(), true
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), true
	case int64:
		return strconv.FormatInt(t, 10), true
	case int:
		return strconv.Itoa(t), true
	case bool:
		return strconv.FormatBool(t), true
	}
	return "", false
}

func integer(in map[string]any, key string) (int64, bool, error) {
	v, ok := in[key]
	if !ok || v == nil {
		return 0, false, nil
	}
	f, err := number(v)
	if err != nil {
		return 0, true, bad(key, "number")
	}
	if math.Abs(f) > 1e15 {
		return 0, true, bad(key, "range")
	}
	return int64(math.Round(f)), true, nil
}

func number(v any) (float64, error) {
	switch t := v.(type) {
	case float64:
		return t, nil
	case int64:
		return float64(t), nil
	case int:
		return float64(t), nil
	case json.Number:
		return t.Float64()
	case string:
		s := strings.ReplaceAll(strings.TrimSpace(t), " ", "")
		if s == "" {
			return 0, fmt.Errorf("empty")
		}
		if strings.Count(s, ".") > 1 { // 1.234.567: dots are thousands separators
			s = strings.ReplaceAll(s, ".", "")
		}
		s = strings.ReplaceAll(s, ",", "")
		return strconv.ParseFloat(s, 64)
	}
	return 0, fmt.Errorf("not a number")
}

func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "true", "1", "yes", "paid":
			return true
		}
	case json.Number:
		f, _ := t.Float64()
		return f != 0
	case float64:
		return t != 0
	case int64:
		return t != 0
	}
	return false
}

var (
	dateRe     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	monthRe    = regexp.MustCompile(`^\d{4}-\d{2}$`)
	currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
	keyRe      = regexp.MustCompile(`^[^\x00-\x1f]{1,200}$`)
)

func day(in map[string]any, key string) (time.Time, bool, error) {
	s, ok := str(in, key)
	if !ok || s == "" {
		return time.Time{}, false, nil
	}
	if !dateRe.MatchString(s) {
		return time.Time{}, true, bad(key, "date")
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, true, bad(key, "date")
	}
	return t, true, nil
}

func init() {
	register(&Kind{
		Name:     "invoice",
		Fields:   []string{"externalKey", "name", "period", "amountMinor", "currency", "issuedOn", "dueOn", "paid", "paidOn", "url", "items"},
		Required: []string{"externalKey", "name", "amountMinor", "currency"},
		Numeric:  nil,
		normalize: func(in map[string]any) (Normalized, error) {
			key, ok := str(in, "externalKey")
			if !ok || !keyRe.MatchString(key) {
				return Normalized{}, bad("externalKey", "required")
			}
			name, ok := str(in, "name")
			if !ok || name == "" || len(name) > 200 {
				return Normalized{}, bad("name", "required")
			}
			amount, ok, err := integer(in, "amountMinor")
			if err != nil {
				return Normalized{}, err
			}
			if !ok || amount < 0 {
				return Normalized{}, bad("amountMinor", "required")
			}
			cur, _ := str(in, "currency")
			cur = strings.ToUpper(cur)
			if !currencyRe.MatchString(cur) {
				return Normalized{}, bad("currency", "currency")
			}
			period, _ := str(in, "period")
			if len(period) > 64 {
				return Normalized{}, bad("period", "length")
			}
			issued, hasIssued, err := day(in, "issuedOn")
			if err != nil {
				return Normalized{}, err
			}
			due, hasDue, err := day(in, "dueOn")
			if err != nil {
				return Normalized{}, err
			}
			// A monthly invoice often names only the month: the first day of it stands for the issue date.
			if !hasIssued && !hasDue {
				if !monthRe.MatchString(period) {
					return Normalized{}, bad("issuedOn", "required")
				}
				t, err := time.Parse("2006-01", period)
				if err != nil {
					return Normalized{}, bad("period", "month")
				}
				issued, hasIssued = t, true
			}
			if !hasIssued {
				issued = due
			}
			if !hasDue {
				due = issued
			}
			link, _ := str(in, "url")
			if link != "" && !(strings.HasPrefix(link, "https://") || strings.HasPrefix(link, "http://")) {
				return Normalized{}, bad("url", "http")
			}
			p := map[string]any{
				"externalKey": key, "name": name, "period": period, "amountMinor": amount, "currency": cur,
				"issuedOn": issued.Format("2006-01-02"), "dueOn": due.Format("2006-01-02"), "paid": truthy(in["paid"]), "url": link,
			}
			if paidOn, ok, err := day(in, "paidOn"); err != nil {
				return Normalized{}, err
			} else if ok {
				p["paidOn"] = paidOn.Format("2006-01-02")
			}
			if raw, ok := in["items"]; ok && raw != nil {
				items, err := invoiceItems(raw)
				if err != nil {
					return Normalized{}, err
				}
				if len(items) > 0 {
					p["items"] = items
				}
			}
			return Normalized{ExternalKey: key, Payload: p, OccurredAt: issued}, nil
		},
	})

	register(&Kind{
		Name:     "usage",
		Fields:   []string{"meterId", "granularity", "periodStart", "quantity", "unit", "costMinor", "average", "externalKey"},
		Required: []string{"meterId", "granularity", "periodStart", "quantity", "unit"},
		Numeric:  []string{"quantity", "costMinor"},
		normalize: func(in map[string]any) (Normalized, error) {
			meter, ok := str(in, "meterId")
			if !ok || meter == "" || len(meter) > 100 {
				return Normalized{}, bad("meterId", "required")
			}
			gran, _ := str(in, "granularity")
			switch gran {
			case "hour", "day", "month":
			default:
				return Normalized{}, bad("granularity", "hour|day|month")
			}
			raw, ok := str(in, "periodStart")
			if !ok || raw == "" {
				return Normalized{}, bad("periodStart", "required")
			}
			start, err := parseTime(raw)
			if err != nil {
				return Normalized{}, bad("periodStart", "date")
			}
			var stamp string
			switch gran {
			case "hour":
				start = start.UTC().Truncate(time.Hour)
				stamp = start.Format(time.RFC3339)
			case "day":
				start = time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
				stamp = start.Format("2006-01-02")
			default:
				start = time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, time.UTC)
				stamp = start.Format("2006-01-02")
			}
			qv, ok := in["quantity"]
			if !ok || qv == nil {
				return Normalized{}, bad("quantity", "required")
			}
			q, err := number(qv)
			if err != nil || q < 0 || math.IsNaN(q) || math.IsInf(q, 0) {
				return Normalized{}, bad("quantity", "number")
			}
			unit, _ := str(in, "unit")
			if unit == "" || len(unit) > 16 {
				return Normalized{}, bad("unit", "required")
			}
			p := map[string]any{"meterId": meter, "granularity": gran, "periodStart": stamp, "quantity": q, "unit": unit}
			if cost, ok, err := integer(in, "costMinor"); err != nil {
				return Normalized{}, err
			} else if ok {
				p["costMinor"] = cost
			}
			if av, ok := in["average"]; ok && av != nil {
				f, err := number(av)
				if err != nil {
					return Normalized{}, bad("average", "number")
				}
				p["average"] = f
			}
			key, ok := str(in, "externalKey")
			if !ok || key == "" {
				key = meter + "|" + gran + "|" + stamp
			}
			if !keyRe.MatchString(key) {
				return Normalized{}, bad("externalKey", "length")
			}
			return Normalized{ExternalKey: key, Payload: p, OccurredAt: start}, nil
		},
	})
}

func parseTime(s string) (time.Time, error) {
	for _, l := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("date")
}

// invoiceItems accepts [{name, unitAmountMinor, quantity}] (the lines of an invoice; billing turns them into bill items).
func invoiceItems(raw any) ([]map[string]any, error) {
	list, ok := raw.([]any)
	if !ok {
		return nil, bad("items", "list")
	}
	if len(list) > 100 {
		return nil, bad("items", "count")
	}
	var out []map[string]any
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, bad("items", "list")
		}
		name, _ := str(m, "name")
		unit, ok, err := integer(m, "unitAmountMinor")
		if err != nil || !ok || unit < 0 || name == "" {
			return nil, bad("items", "item")
		}
		qty := int64(1)
		if q, ok, err := integer(m, "quantity"); err != nil {
			return nil, bad("items", "item")
		} else if ok {
			qty = q
		}
		out = append(out, map[string]any{"name": name, "unitAmountMinor": unit, "quantity": qty})
	}
	return out, nil
}

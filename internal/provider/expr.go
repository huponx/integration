package provider

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Expressions (the values of `map`): 'literal', 123, $.json.path (of the current element), {{variable}} templates and the
// functions concat, int, date, pad, lower, upper, trim. No scripts: this is all there is.

type node interface{}

type litNode struct{ v any }
type pathNode struct{ p string }
type tmplNode struct{ s string }
type callNode struct {
	name string
	args []node
}

var funcs = map[string]bool{"not": true, "and": true, "or": true, "gte": true, "lte": true, "addDays": true, "addMonths": true, "concat": true, "int": true, "date": true, "pad": true, "lower": true, "upper": true, "trim": true}

// Check reports an expression that cannot be parsed or uses an unknown function.
func CheckExpr(e string) error { _, err := parseExpr(e); return err }

func parseExpr(e string) (node, error) {
	e = strings.TrimSpace(e)
	if e == "" {
		return nil, fmt.Errorf("empty expression")
	}
	switch {
	case e[0] == '\'':
		if len(e) < 2 || e[len(e)-1] != '\'' {
			return nil, fmt.Errorf("unterminated literal %s", e)
		}
		return litNode{strings.ReplaceAll(e[1:len(e)-1], `\'`, "'")}, nil
	case e[0] == '$':
		if err := CheckPath(e); err != nil {
			return nil, err
		}
		return pathNode{e}, nil
	case strings.HasPrefix(e, "{{"):
		if err := checkTemplate(e); err != nil {
			return nil, err
		}
		return tmplNode{e}, nil
	}
	if f, err := strconv.ParseFloat(e, 64); err == nil {
		return litNode{f}, nil
	}
	if i := strings.IndexByte(e, '('); i > 0 && e[len(e)-1] == ')' {
		name := strings.TrimSpace(e[:i])
		if !funcs[name] {
			return nil, fmt.Errorf("unknown function %q", name)
		}
		parts, err := splitArgs(e[i+1 : len(e)-1])
		if err != nil {
			return nil, err
		}
		c := callNode{name: name}
		for _, p := range parts {
			n, err := parseExpr(p)
			if err != nil {
				return nil, err
			}
			c.args = append(c.args, n)
		}
		return c, nil
	}
	return nil, fmt.Errorf("cannot read expression %q", e)
}

func splitArgs(s string) ([]string, error) {
	var out []string
	depth, start := 0, 0
	quote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote:
			if c == '\\' {
				i++
			} else if c == '\'' {
				quote = false
			}
		case c == '\'':
			quote = true
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
		case c == ',' && depth == 0:
			out = append(out, strings.TrimSpace(s[start:i]))
			start = i + 1
		}
	}
	if quote || depth != 0 {
		return nil, fmt.Errorf("unbalanced arguments")
	}
	if last := strings.TrimSpace(s[start:]); last != "" || len(out) > 0 {
		out = append(out, last)
	}
	return out, nil
}

// env is what an expression sees: the current element of the list and the variables.
type env struct {
	doc  any
	vars map[string]any
}

// EvalExpr evaluates an expression against an element and variables.
func EvalExpr(e string, doc any, vars map[string]any) (any, error) {
	n, err := parseExpr(e)
	if err != nil {
		return nil, err
	}
	return eval(n, env{doc: doc, vars: vars})
}

func eval(n node, en env) (any, error) {
	switch t := n.(type) {
	case litNode:
		return t.v, nil
	case pathNode:
		v, _, err := First(en.doc, t.p)
		return v, err
	case tmplNode:
		return renderValue(t.s, en.vars)
	case callNode:
		args := make([]any, len(t.args))
		for i, a := range t.args {
			v, err := eval(a, en)
			if err != nil {
				return nil, err
			}
			args[i] = v
		}
		return call(t.name, args, t.args)
	}
	return nil, fmt.Errorf("bad expression")
}

func call(name string, args []any, nodes []node) (any, error) {
	switch name {
	case "concat":
		var sb strings.Builder
		for _, a := range args {
			sb.WriteString(toString(a))
		}
		return sb.String(), nil
	case "int":
		if len(args) != 1 {
			return nil, fmt.Errorf("int takes one argument")
		}
		f, err := toFloat(args[0])
		if err != nil {
			return nil, fmt.Errorf("int: not a number")
		}
		return int64(math.Round(f)), nil
	case "pad":
		if len(args) != 2 {
			return nil, fmt.Errorf("pad(value, width)")
		}
		w, err := toFloat(args[1])
		if err != nil {
			return nil, fmt.Errorf("pad: width")
		}
		s := toString(args[0])
		for len(s) < int(w) {
			s = "0" + s
		}
		return s, nil
	case "lower", "upper", "trim":
		if len(args) != 1 {
			return nil, fmt.Errorf("%s takes one argument", name)
		}
		s := toString(args[0])
		switch name {
		case "lower":
			return strings.ToLower(s), nil
		case "upper":
			return strings.ToUpper(s), nil
		}
		return strings.TrimSpace(s), nil
	case "and", "or":
		if len(args) < 2 {
			return nil, fmt.Errorf("%s takes two or more arguments", name)
		}
		for _, a := range args {
			if truthy(a) == (name == "or") {
				return name == "or", nil
			}
		}
		return name == "and", nil
	case "gte", "lte":
		if len(args) != 2 {
			return nil, fmt.Errorf("%s(a, b)", name)
		}
		// numbers compare as numbers, anything else (dates are YYYY-MM-DD) as text; a missing value is never kept
		if args[0] == nil || args[1] == nil {
			return false, nil
		}
		c := 0
		a, ea := toFloat(args[0])
		b, eb := toFloat(args[1])
		if ea == nil && eb == nil {
			c = cmpFloat(a, b)
		} else {
			c = strings.Compare(toString(args[0]), toString(args[1]))
		}
		if name == "gte" {
			return c >= 0, nil
		}
		return c <= 0, nil
	case "not":
		if len(args) != 1 {
			return nil, fmt.Errorf("not takes one argument")
		}
		return !truthy(args[0]), nil
	case "addDays", "addMonths":
		if len(args) != 2 {
			return nil, fmt.Errorf("%s(date, n)", name)
		}
		n, err := toFloat(args[1])
		if err != nil {
			return nil, fmt.Errorf("%s: n is not a number", name)
		}
		t, err := time.Parse("2006-01-02", strings.TrimSpace(toString(args[0])))
		if err != nil {
			return nil, fmt.Errorf("%s: the date must be YYYY-MM-DD", name)
		}
		if name == "addDays" {
			return t.AddDate(0, 0, int(n)).Format("2006-01-02"), nil
		}
		return t.AddDate(0, int(n), 0).Format("2006-01-02"), nil
	case "date":
		if len(args) < 1 {
			return nil, fmt.Errorf("date(value, layouts...)")
		}
		if args[0] == nil {
			return nil, nil
		}
		layouts := []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"}
		if len(args) > 1 {
			layouts = layouts[:0]
			for _, l := range args[1:] {
				layouts = append(layouts, toString(l))
			}
		}
		s := strings.TrimSpace(toString(args[0]))
		for _, l := range layouts {
			if t, err := time.Parse(l, s); err == nil {
				return t.Format("2006-01-02"), nil
			}
		}
		return nil, fmt.Errorf("date: no layout matches")
	}
	return nil, fmt.Errorf("unknown function %q", name)
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func toFloat(v any) (float64, error) {
	switch t := v.(type) {
	case float64:
		return t, nil
	case int64:
		return float64(t), nil
	case json.Number:
		return t.Float64()
	case string:
		s := strings.ReplaceAll(strings.TrimSpace(t), " ", "")
		if strings.Count(s, ".") > 1 {
			s = strings.ReplaceAll(s, ".", "")
		}
		return strconv.ParseFloat(strings.ReplaceAll(s, ",", ""), 64)
	}
	return 0, fmt.Errorf("not a number")
}

func toString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(t, 10)
	case bool:
		return strconv.FormatBool(t)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// ---- templates ----

func checkTemplate(s string) error {
	_, err := walkTemplate(s, func(string) (string, error) { return "", nil })
	return err
}

// walkTemplate replaces every {{name}} with fn(name).
func walkTemplate(s string, fn func(name string) (string, error)) (string, error) {
	var sb strings.Builder
	for {
		i := strings.Index(s, "{{")
		if i < 0 {
			sb.WriteString(s)
			return sb.String(), nil
		}
		j := strings.Index(s[i:], "}}")
		if j < 0 {
			return "", fmt.Errorf("unterminated {{ in template")
		}
		name := strings.TrimSpace(s[i+2 : i+j])
		if name == "" {
			return "", fmt.Errorf("empty {{}} in template")
		}
		v, err := fn(name)
		if err != nil {
			return "", err
		}
		sb.WriteString(s[:i])
		sb.WriteString(v)
		s = s[i+j+2:]
	}
}

// lookup resolves {{name}}, or {{name|layout}}: a date variable (YYYY-MM-DD, like from and to) formatted with a Go
// layout, for the providers that want 02-01-2006.
func lookup(vars map[string]any, name string) (any, error) {
	if base, layout, ok := strings.Cut(name, "|"); ok {
		v, err := lookup(vars, strings.TrimSpace(base))
		if err != nil {
			return nil, err
		}
		t, err := time.Parse("2006-01-02", toString(v))
		if err != nil {
			return nil, fmt.Errorf("variable %q is not a date", strings.TrimSpace(base))
		}
		return t.Format(strings.TrimSpace(layout)), nil
	}
	var cur any = vars
	for _, part := range strings.Split(name, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("variable %q is not set", name)
		}
		cur, ok = m[part]
		if !ok {
			return nil, fmt.Errorf("variable %q is not set", name)
		}
	}
	if cur == nil {
		return nil, fmt.Errorf("variable %q is not set", name)
	}
	return cur, nil
}

// renderValue renders a template; a template that is exactly one {{var}} keeps the type of the variable.
func renderValue(s string, vars map[string]any) (any, error) {
	t := strings.TrimSpace(s)
	if strings.HasPrefix(t, "{{") && strings.HasSuffix(t, "}}") && strings.Count(t, "{{") == 1 {
		return lookup(vars, strings.TrimSpace(t[2:len(t)-2]))
	}
	return renderString(s, vars, nil)
}

// renderString renders a template to text; esc (may be nil) escapes each value.
func renderString(s string, vars map[string]any, esc func(string) string) (string, error) {
	return walkTemplate(s, func(name string) (string, error) {
		v, err := lookup(vars, name)
		if err != nil {
			return "", err
		}
		out := toString(v)
		if esc != nil {
			out = esc(out)
		}
		return out, nil
	})
}

// renderURL escapes each value for the place it lands in: the path before "?", the query after it.
func renderURL(s string, vars map[string]any) (string, error) {
	q := strings.IndexByte(s, '?')
	var sb strings.Builder
	pos := 0
	for {
		i := strings.Index(s[pos:], "{{")
		if i < 0 {
			sb.WriteString(s[pos:])
			return sb.String(), nil
		}
		i += pos
		j := strings.Index(s[i:], "}}")
		if j < 0 {
			return "", fmt.Errorf("unterminated {{ in url")
		}
		v, err := lookup(vars, strings.TrimSpace(s[i+2:i+j]))
		if err != nil {
			return "", err
		}
		sb.WriteString(s[pos:i])
		if q >= 0 && i > q {
			sb.WriteString(url.QueryEscape(toString(v)))
		} else {
			sb.WriteString(url.PathEscape(toString(v)))
		}
		pos = i + j + 2
	}
}

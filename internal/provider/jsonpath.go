package provider

import (
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// The paths of a JSON answer. (The paths of an html answer are CSS selectors: htmlpath.go; Select and First look at the
// kind of document.)
//
// A deliberately small JSONPath: $ . name . * [n] [*] ['name']. Alternatives are separated by "||": the first one that
// selects something wins, so a spec can read both {"data":[...]} and a bare [...].

type pathStep struct {
	key      string
	index    int
	wildcard bool // [*]: the elements of an array
	members  bool // .*: the values of an object
	isIndex  bool
}

func parsePath(p string) ([]pathStep, error) {
	p = strings.TrimSpace(p)
	if !strings.HasPrefix(p, "$") {
		return nil, fmt.Errorf("path %q must start with $", p)
	}
	var out []pathStep
	i := 1
	for i < len(p) {
		switch p[i] {
		case '.':
			i++
			if i < len(p) && p[i] == '*' {
				out = append(out, pathStep{members: true})
				i++
				continue
			}
			j := i
			for j < len(p) && p[j] != '.' && p[j] != '[' {
				j++
			}
			if j == i {
				return nil, fmt.Errorf("path %q: empty name", p)
			}
			out = append(out, pathStep{key: p[i:j]})
			i = j
		case '[':
			end := strings.IndexByte(p[i:], ']')
			if end < 0 {
				return nil, fmt.Errorf("path %q: missing ]", p)
			}
			inner := strings.TrimSpace(p[i+1 : i+end])
			i += end + 1
			switch {
			case inner == "*":
				out = append(out, pathStep{wildcard: true})
			case len(inner) >= 2 && (inner[0] == '\'' || inner[0] == '"') && inner[len(inner)-1] == inner[0]:
				out = append(out, pathStep{key: inner[1 : len(inner)-1]})
			default:
				n, err := strconv.Atoi(inner)
				if err != nil || n < 0 {
					return nil, fmt.Errorf("path %q: bad index", p)
				}
				out = append(out, pathStep{index: n, isIndex: true})
			}
		default:
			return nil, fmt.Errorf("path %q: unexpected %q", p, p[i])
		}
	}
	return out, nil
}

func splitAlternatives(p string) []string {
	var out []string
	for _, a := range strings.Split(p, "||") {
		out = append(out, strings.TrimSpace(a))
	}
	return out
}

// CheckPath reports a path that cannot be parsed.
func CheckPath(p string) error {
	for _, a := range splitAlternatives(p) {
		if _, err := parsePath(a); err != nil {
			return err
		}
	}
	return nil
}

// Select returns what the path selects in doc (empty when nothing).
func Select(doc any, path string) ([]any, error) {
	if n, ok := doc.(*html.Node); ok {
		return selectHTML(n, path)
	}
	for _, alt := range splitAlternatives(path) {
		steps, err := parsePath(alt)
		if err != nil {
			return nil, err
		}
		cur := []any{doc}
		for _, s := range steps {
			var next []any
			for _, c := range cur {
				switch {
				case s.wildcard:
					if t, ok := c.([]any); ok {
						next = append(next, t...)
					}
				case s.members:
					if t, ok := c.(map[string]any); ok {
						for _, v := range t {
							next = append(next, v)
						}
					}
				case s.isIndex:
					if a, ok := c.([]any); ok && s.index < len(a) {
						next = append(next, a[s.index])
					}
				default:
					if m, ok := c.(map[string]any); ok {
						if v, ok := m[s.key]; ok {
							next = append(next, v)
						}
					}
				}
			}
			cur = next
		}
		if len(cur) > 0 {
			return cur, nil
		}
	}
	return nil, nil
}

// First returns the first selected value (the text of it, when it is an element of a page).
func First(doc any, path string) (any, bool, error) {
	v, err := Select(doc, path)
	if err != nil || len(v) == 0 {
		return nil, false, err
	}
	if n, ok := v[0].(*html.Node); ok {
		return nodeText(n), true, nil
	}
	return v[0], true, nil
}

// Present says whether the path points at something that counts as "yes": a truthy value in JSON, any match in a page.
func Present(doc any, path string) bool {
	if _, ok := doc.(*html.Node); ok {
		v, _ := Select(doc, path)
		return len(v) > 0
	}
	v, ok, _ := First(doc, path)
	return ok && truthy(v)
}

func isHTMLDoc(doc any) bool {
	_, ok := doc.(*html.Node)
	return ok
}

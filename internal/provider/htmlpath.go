package provider

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

// The paths of an `html` answer are CSS selectors, with what to take from the elements they select:
//
//	tr.bill            the elements themselves (a `list`, a `foreach`; as a value: their text)
//	td.amount::text    the text of the element, whitespace collapsed
//	a.download@href    one attribute of the element
//	@data-id           (no selector) the attribute of the element the path is relative to
//
// Alternatives are separated by "||", like the JSONPath: the first one that selects something wins. A path selects
// inside the element it is read on (the whole page for a step, the row for the `map` of a list).

const maxSelector = 300

type htmlPath struct {
	sel  cascadia.Selector // nil: the element itself
	attr string
	text bool
}

var (
	attrRe     = regexp.MustCompile(`@([A-Za-z_:][-A-Za-z0-9_:.]*)$`)
	pathCache  sync.Map // string -> htmlPath
	skipInText = map[string]bool{"script": true, "style": true, "noscript": true, "template": true}
)

func parseHTMLPath(p string) (htmlPath, error) {
	if v, ok := pathCache.Load(p); ok {
		return v.(htmlPath), nil
	}
	raw := strings.TrimSpace(p)
	if raw == "" {
		return htmlPath{}, fmt.Errorf("empty selector")
	}
	if len(raw) > maxSelector {
		return htmlPath{}, fmt.Errorf("selector is longer than %d characters", maxSelector)
	}
	var hp htmlPath
	s := raw
	if strings.HasSuffix(s, "::text") {
		hp.text = true
		s = strings.TrimSpace(strings.TrimSuffix(s, "::text"))
	} else if m := attrRe.FindStringSubmatchIndex(s); m != nil {
		hp.attr = s[m[2]:m[3]]
		s = strings.TrimSpace(s[:m[0]])
	}
	if s == "" {
		if !hp.text && hp.attr == "" {
			return htmlPath{}, fmt.Errorf("empty selector")
		}
	} else {
		sel, err := cascadia.Compile(s)
		if err != nil {
			return htmlPath{}, fmt.Errorf("selector %q: %v", raw, err)
		}
		hp.sel = sel
	}
	pathCache.Store(p, hp)
	return hp, nil
}

// CheckPathHTML reports a selector that cannot be parsed.
func CheckPathHTML(p string) error {
	for _, a := range splitAlternatives(p) {
		if _, err := parseHTMLPath(a); err != nil {
			return err
		}
	}
	return nil
}

// CheckSelector reports a plain CSS selector (no ::text or @attr) that cannot be parsed.
func CheckSelector(s string) error {
	if len(s) > maxSelector {
		return fmt.Errorf("selector is longer than %d characters", maxSelector)
	}
	if _, err := cascadia.Compile(s); err != nil {
		return fmt.Errorf("selector %q: %v", s, err)
	}
	return nil
}

// selectHTML returns what the path selects inside root: elements, or strings when the path ends in ::text or @attr.
func selectHTML(root *html.Node, path string) ([]any, error) {
	for _, alt := range splitAlternatives(path) {
		hp, err := parseHTMLPath(alt)
		if err != nil {
			return nil, err
		}
		nodes := []*html.Node{root}
		if hp.sel != nil {
			nodes = hp.sel.MatchAll(root)
		}
		var out []any
		for _, n := range nodes {
			switch {
			case hp.text:
				out = append(out, nodeText(n))
			case hp.attr != "":
				if v, ok := nodeAttr(n, hp.attr); ok {
					out = append(out, v)
				}
			default:
				out = append(out, n)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return nil, nil
}

// nodeText is the text of an element with the whitespace collapsed (scripts and styles are not text).
func nodeText(n *html.Node) string {
	var parts []string
	var walk func(*html.Node)
	walk = func(c *html.Node) {
		switch c.Type {
		case html.TextNode:
			parts = append(parts, c.Data)
		case html.ElementNode:
			if skipInText[c.Data] {
				return
			}
		}
		for k := c.FirstChild; k != nil; k = k.NextSibling {
			walk(k)
		}
	}
	walk(n)
	return strings.Join(strings.Fields(strings.Join(parts, " ")), " ")
}

func nodeAttr(n *html.Node, name string) (string, bool) {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, name) {
			return a.Val, true
		}
	}
	return "", false
}

// itemVar is {{item.x}} when the item is an element: x is "text" or the name of an attribute.
func itemVar(n *html.Node, name string) (string, bool) {
	if name == "text" {
		return nodeText(n), true
	}
	return nodeAttr(n, name)
}

// hiddenInputs collects the <input type=hidden> of the first element that the selector finds in doc (the form of a
// WebForms page needs all of them back: __VIEWSTATE, __EVENTVALIDATION and the rest).
func hiddenInputs(doc *html.Node, formSel string) (map[string]string, error) {
	if doc == nil {
		return nil, fmt.Errorf("no page was read before this request, so there is no form to copy")
	}
	sel, err := cascadia.Compile(formSel)
	if err != nil {
		return nil, fmt.Errorf("formFrom %q: %v", formSel, err)
	}
	form := sel.MatchFirst(doc)
	if form == nil {
		return nil, fmt.Errorf("formFrom: the selector matched nothing in the last page")
	}
	out := map[string]string{}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "input" {
			if t, _ := nodeAttr(n, "type"); strings.EqualFold(strings.TrimSpace(t), "hidden") {
				if name, ok := nodeAttr(n, "name"); ok && name != "" {
					out[name], _ = nodeAttr(n, "value")
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(form)
	return out, nil
}

// parseHTML reads a page in the charset it declares (many local providers still use windows-125x or UTF-8 with a BOM).
func parseHTML(data []byte, contentType string) (*html.Node, error) {
	r, err := charset.NewReader(bytes.NewReader(data), contentType)
	if err != nil {
		return html.Parse(bytes.NewReader(data))
	}
	return html.Parse(r)
}

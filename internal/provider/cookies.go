package provider

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"
)

// cookiesKey is the entry of Session.Exported that holds the cookies (a spec cannot name a variable like this: keys
// start with a letter).
const cookiesKey = "_cookies"

const (
	maxCookiesPerHost = 30
	maxCookieValue    = 4096
	maxCookiesTotal   = 200
)

// cookieJar keeps the cookies of one session. They belong to the exact host that set them (the Domain and Path of a
// cookie are ignored): the engine only talks to allowedHosts, and a cookie of one host is never sent to another.
type cookieJar struct {
	hosts map[string]map[string]jarCookie
}

type jarCookie struct {
	Value  string `json:"v"`
	Secure bool   `json:"s,omitempty"`
}

func (j *cookieJar) empty() bool { return j == nil || len(j.hosts) == 0 }

// header is the Cookie header for a request to host ("" when there is none).
func (j *cookieJar) header(host string, https bool) string {
	if j == nil {
		return ""
	}
	m := j.hosts[host]
	names := make([]string, 0, len(m))
	for n, c := range m {
		if c.Secure && !https {
			continue
		}
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, (&http.Cookie{Name: n, Value: m[n].Value}).String())
	}
	return strings.Join(parts, "; ")
}

// store takes the cookies of an answer; the values it keeps are returned (they are secrets to mask).
func (j *cookieJar) store(host string, cs []*http.Cookie, now time.Time) []string {
	var kept []string
	for _, c := range cs {
		if c.Name == "" || len(c.Value) > maxCookieValue {
			continue
		}
		m := j.hosts[host]
		if c.MaxAge < 0 || (!c.Expires.IsZero() && c.Expires.Before(now)) {
			delete(m, c.Name)
			continue
		}
		if m == nil {
			if j.hosts == nil {
				j.hosts = map[string]map[string]jarCookie{}
			}
			m = map[string]jarCookie{}
			j.hosts[host] = m
		}
		if _, known := m[c.Name]; !known && len(m) >= maxCookiesPerHost {
			continue
		}
		m[c.Name] = jarCookie{Value: c.Value, Secure: c.Secure}
		kept = append(kept, c.Value)
	}
	return kept
}

func (j *cookieJar) encode() string {
	b, _ := json.Marshal(j.hosts)
	return string(b)
}

// decodeJar reads what encode wrote; anything unreadable gives an empty jar.
func decodeJar(s string) (*cookieJar, []string) {
	j := &cookieJar{}
	var hosts map[string]map[string]jarCookie
	if json.Unmarshal([]byte(s), &hosts) != nil {
		return j, nil
	}
	var values []string
	total := 0
	for h, m := range hosts {
		for n, c := range m {
			if total++; total > maxCookiesTotal || len(c.Value) > maxCookieValue {
				continue
			}
			if j.hosts == nil {
				j.hosts = map[string]map[string]jarCookie{}
			}
			if j.hosts[h] == nil {
				j.hosts[h] = map[string]jarCookie{}
			}
			j.hosts[h][n] = c
			values = append(values, c.Value)
		}
	}
	return j, values
}

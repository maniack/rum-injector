// Package beacon validates and rewrites Faro-wire beacons before they are
// forwarded to the collector.
package beacon

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// MaxSize matches the collector's max_allowed_payload_size.
const MaxSize = 256 << 10

var (
	ErrTooLarge     = errors.New("beacon too large")
	ErrInvalid      = errors.New("beacon is not a Faro payload")
	ErrHostMismatch = errors.New("meta.page.url host does not match the request host")
)

var reEdge = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// NormalizeEdge returns the edge label to stamp, or "unknown".
func NormalizeEdge(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if reEdge.MatchString(v) {
		return v
	}
	return "unknown"
}

// NormalizeHost lowercases an :authority / Host value and strips the port.
func NormalizeHost(authority string) string {
	h := strings.ToLower(authority)
	if strings.HasPrefix(h, "[") { // IPv6 literal
		if i := strings.LastIndexByte(h, ']'); i >= 0 {
			return h[:i+1]
		}
		return h
	}
	if i := strings.LastIndexByte(h, ':'); i >= 0 {
		h = h[:i]
	}
	return strings.TrimSuffix(h, ".")
}

// EdgeAttr is the OTLP attribute that carries the edge label on traces.
const EdgeAttr = "rum.edge"

// Rewrite checks that the beacon belongs to host (so page_url cannot be
// forged to another site) and stamps the gateway's edge label on
// meta.user.attributes.edge and on the resource of every OTLP resourceSpans
// entry (as rum.edge), dropping any client-supplied country and span-level
// rum.edge. Everything else is passed through untouched.
func Rewrite(body []byte, host, edge string) ([]byte, error) {
	if len(body) > MaxSize {
		return nil, ErrTooLarge
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var p map[string]any
	if err := dec.Decode(&p); err != nil || p == nil {
		return nil, ErrInvalid
	}
	meta, ok := p["meta"].(map[string]any)
	if !ok {
		return nil, ErrInvalid
	}
	page, _ := meta["page"].(map[string]any)
	raw, _ := page["url"].(string)
	u, err := url.Parse(raw)
	if raw == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, ErrInvalid
	}
	if NormalizeHost(u.Host) != host {
		return nil, ErrHostMismatch
	}
	user, _ := meta["user"].(map[string]any)
	if user == nil {
		user = map[string]any{}
		meta["user"] = user
	}
	attrs, _ := user["attributes"].(map[string]any)
	if attrs == nil {
		attrs = map[string]any{}
		user["attributes"] = attrs
	}
	attrs["edge"] = edge
	delete(attrs, "country")
	stampTraces(p["traces"], edge)

	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(p); err != nil {
		return nil, ErrInvalid
	}
	return bytes.TrimRight(out.Bytes(), "\n"), nil
}

// stampTraces sets rum.edge on each resourceSpans[].resource and removes any
// rum.edge the client put on individual spans, so the trace side carries the
// same trusted label as meta. Malformed trace payloads are left as they are.
func stampTraces(traces any, edge string) {
	t, _ := traces.(map[string]any)
	rss, _ := t["resourceSpans"].([]any)
	for _, r := range rss {
		rs, ok := r.(map[string]any)
		if !ok {
			continue
		}
		res, _ := rs["resource"].(map[string]any)
		if res == nil {
			res = map[string]any{}
			rs["resource"] = res
		}
		res["attributes"] = setAttr(res["attributes"], EdgeAttr, edge)
		sss, _ := rs["scopeSpans"].([]any)
		for _, ss := range sss {
			ssm, _ := ss.(map[string]any)
			spans, _ := ssm["spans"].([]any)
			for _, sp := range spans {
				if spm, ok := sp.(map[string]any); ok {
					if a, ok := spm["attributes"].([]any); ok {
						spm["attributes"] = dropAttr(a, EdgeAttr)
					}
				}
			}
		}
	}
}

func setAttr(attrs any, key, val string) []any {
	a, _ := attrs.([]any)
	a = dropAttr(a, key)
	return append(a, map[string]any{"key": key, "value": map[string]any{"stringValue": val}})
}

func dropAttr(a []any, key string) []any {
	out := a[:0:0]
	for _, kv := range a {
		if m, ok := kv.(map[string]any); ok && m["key"] == key {
			continue
		}
		out = append(out, kv)
	}
	return out
}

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

// Rewrite checks that the beacon belongs to host (so page_url cannot be
// forged to another site) and stamps meta.user.attributes.edge with the
// gateway's value, dropping any client-supplied country. Everything else is
// passed through untouched.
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

	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(p); err != nil {
		return nil, ErrInvalid
	}
	return bytes.TrimRight(out.Bytes(), "\n"), nil
}

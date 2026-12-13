// Package inject holds the pure HTML-side logic: CSP inspection, the script
// tag and the streaming <head> rewriter.
package inject

import (
	"bytes"
	"regexp"
	"strconv"
	"strings"
)

// HeadWindow is how far into the body <head> is searched for before giving up.
const HeadWindow = 64 << 10

// maxCarry bounds the tail held back between chunks while a possible "<head"
// tag is split across a chunk boundary.
const maxCarry = 1024

// Mode is how the collector gets onto the page.
type Mode int

const (
	// Inline embeds the collector without a nonce (no CSP or 'unsafe-inline').
	Inline Mode = iota
	// InlineNonce embeds the collector with the page's CSP nonce.
	InlineNonce
	// External references /__rum/m.js (same code) when inline is not allowed.
	External
)

func (m Mode) String() string {
	switch m {
	case Inline:
		return "inline"
	case InlineNonce:
		return "inline_nonce"
	default:
		return "external"
	}
}

var (
	reScriptSrc  = regexp.MustCompile(`script-src\s([^;]*)`)
	reDefaultSrc = regexp.MustCompile(`default-src\s([^;]*)`)
	reNonce      = regexp.MustCompile(`'nonce-([A-Za-z0-9+/=_-]+)'`)
	reHash       = regexp.MustCompile(`'sha\d+-`)
)

// CSPMode decides how to inject given the Content-Security-Policy header value.
// It mirrors the Lua csp_mode: script-src (or default-src without script-src);
// a nonce wins; 'unsafe-inline' counts only without hashes (browsers ignore it
// once a hash or nonce is present).
func CSPMode(csp string) (Mode, string) {
	if csp == "" {
		return Inline, ""
	}
	m := reScriptSrc.FindStringSubmatch(csp)
	if m == nil {
		m = reDefaultSrc.FindStringSubmatch(csp)
	}
	if m == nil {
		return Inline, ""
	}
	dir := m[1]
	if n := reNonce.FindStringSubmatch(dir); n != nil {
		return InlineNonce, n[1]
	}
	if strings.Contains(dir, "'unsafe-inline'") && !reHash.MatchString(dir) {
		return Inline, ""
	}
	return External, ""
}

// PageConfig is what the collector reads from window.__rumCfg / data-*.
// Env must match EnvPattern (validated at startup), so it needs no escaping
// in JS or HTML attributes.
type PageConfig struct {
	Env           string
	FullFaro      bool
	SamplePercent int
}

// EnvPattern restricts PageConfig.Env.
var EnvPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// EscapeInlineJS makes a JS bundle safe to place inside <script>...</script>.
func EscapeInlineJS(js []byte) []byte {
	js = bytes.TrimSpace(js)
	return replaceFold(js, []byte("</script"), []byte(`<\/script`))
}

func replaceFold(s, old, repl []byte) []byte {
	var out []byte
	for {
		i := indexFold(s, old)
		if i < 0 {
			if out == nil {
				return s
			}
			return append(out, s...)
		}
		out = append(out, s[:i]...)
		out = append(out, repl...)
		s = s[i+len(old):]
	}
}

func indexFold(s, sub []byte) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if bytes.EqualFold(s[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
}

// Tag renders the script element. js must already be escaped (EscapeInlineJS).
func Tag(mode Mode, nonce string, cfg PageConfig, js []byte) []byte {
	faro := "0"
	if cfg.FullFaro {
		faro = "1"
	}
	sr := strconv.Itoa(cfg.SamplePercent)
	var b bytes.Buffer
	if mode == External {
		b.WriteString(`<script src="/__rum/m.js" data-env="` + cfg.Env + `" data-faro="` + faro + `" data-sr="` + sr + `" async></script>`)
		return b.Bytes()
	}
	b.WriteString("<script")
	if mode == InlineNonce {
		b.WriteString(` nonce="` + nonce + `"`)
	}
	b.WriteString(`>window.__rumCfg={env:"` + cfg.Env + `",faro:` + faro + ",sr:" + sr + "};")
	b.Write(js)
	b.WriteString("</script>")
	return b.Bytes()
}

// findHeadEnd returns the index just past the '>' of the first <head> or
// <head ...> tag (not <header>), or -1.
func findHeadEnd(s []byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] != '<' {
			continue
		}
		if i+5 > len(s) {
			return -1
		}
		if !bytes.EqualFold(s[i+1:i+5], []byte("head")) {
			continue
		}
		if i+5 == len(s) {
			return -1
		}
		switch c := s[i+5]; c {
		case '>':
			return i + 6
		case ' ', '\t', '\n', '\r', '\f':
			if j := bytes.IndexByte(s[i+5:], '>'); j >= 0 {
				return i + 5 + j + 1
			}
			return -1
		}
	}
	return -1
}

// Rewriter inserts a tag right after <head> in a streamed body. Feed it every
// chunk in order; it returns the bytes to emit for that chunk. A chunk tail
// that may hold the start of a split "<head" tag is held back and emitted
// with the next chunk (or at end of stream).
type Rewriter struct {
	tag   []byte
	seen  int
	done  bool
	carry []byte
	// Injected reports whether the tag went in.
	Injected bool
}

// NewRewriter returns a rewriter that inserts tag.
func NewRewriter(tag []byte) *Rewriter { return &Rewriter{tag: tag} }

// Done reports that the rewriter passes everything through from now on.
func (r *Rewriter) Done() bool { return r.done && r.carry == nil }

// Write processes one chunk. changed is false when out is exactly chunk, so
// the caller can skip sending a body mutation.
func (r *Rewriter) Write(chunk []byte, eos bool) (out []byte, changed bool) {
	if r.done && r.carry == nil {
		return chunk, false
	}
	data := chunk
	hadCarry := r.carry != nil
	if hadCarry {
		data = append(r.carry, chunk...)
		r.carry = nil
	}
	if r.done {
		return data, true
	}
	if e := findHeadEnd(data); e >= 0 {
		out = make([]byte, 0, len(data)+len(r.tag))
		out = append(out, data[:e]...)
		out = append(out, r.tag...)
		out = append(out, data[e:]...)
		r.done, r.Injected = true, true
		return out, true
	}
	r.seen += len(chunk)
	if r.seen > HeadWindow || eos {
		r.done = true
		return data, hadCarry
	}
	if lt := bytes.LastIndexByte(data, '<'); lt >= 0 && len(data)-lt <= maxCarry && bytes.IndexByte(data[lt:], '>') < 0 {
		r.carry = append([]byte(nil), data[lt:]...)
		return data[:lt], true
	}
	return data, hadCarry
}

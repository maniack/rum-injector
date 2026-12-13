package inject

import (
	"bytes"
	"strings"
	"testing"
)

func TestCSPMode(t *testing.T) {
	cases := []struct {
		name, csp string
		mode      Mode
		nonce     string
	}{
		{"none", "", Inline, ""},
		{"no script directives", "img-src 'self'; frame-ancestors 'none'", Inline, ""},
		{"nonce", "default-src 'self'; script-src 'nonce-abc+/=_-123' 'strict-dynamic'", InlineNonce, "abc+/=_-123"},
		{"nonce in default-src", "default-src 'self' 'nonce-xyz'", InlineNonce, "xyz"},
		{"script-src wins over default-src", "default-src 'nonce-aaa'; script-src 'self'", External, ""},
		{"unsafe-inline", "script-src 'self' 'unsafe-inline'", Inline, ""},
		{"unsafe-inline with hash is ignored", "script-src 'self' 'unsafe-inline' 'sha256-AAAA'", External, ""},
		{"self only", "script-src 'self'", External, ""},
		{"bad nonce chars", `script-src 'nonce-a"b'`, External, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, n := CSPMode(c.csp)
			if m != c.mode || n != c.nonce {
				t.Fatalf("CSPMode(%q) = %v,%q; want %v,%q", c.csp, m, n, c.mode, c.nonce)
			}
		})
	}
}

func TestEscapeInlineJS(t *testing.T) {
	got := string(EscapeInlineJS([]byte("  a='</script>';b='</SCRIPT>'\n")))
	want := `a='<\/script>';b='<\/script>'`
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestTag(t *testing.T) {
	js := []byte("JS();")
	cases := []struct {
		mode  Mode
		nonce string
		cfg   PageConfig
		want  string
	}{
		{Inline, "", PageConfig{"prod", true, 100}, `<script>window.__rumCfg={env:"prod",faro:1,sr:100};JS();</script>`},
		{InlineNonce, "n0", PageConfig{"staging", false, 25}, `<script nonce="n0">window.__rumCfg={env:"staging",faro:0,sr:25};JS();</script>`},
		{External, "", PageConfig{"prod", true, 0}, `<script src="/__rum/m.js" data-env="prod" data-faro="1" data-sr="0" async></script>`},
	}
	for _, c := range cases {
		if got := string(Tag(c.mode, c.nonce, c.cfg, js)); got != c.want {
			t.Errorf("Tag(%v) = %q; want %q", c.mode, got, c.want)
		}
	}
}

func TestFindHeadEnd(t *testing.T) {
	cases := map[string]int{
		"<html><head><title>":             12,
		"<HTML><HEAD>":                    12,
		`<html><head lang="en">`:          22,
		"<html><header><head>":            20,
		"<html><head\n data-x=1>":         22,
		"<html><head":                     -1,
		"<html><head ":                    -1,
		"<html><body>no head here</body>": -1,
	}
	for in, want := range cases {
		if got := findHeadEnd([]byte(in)); got != want {
			t.Errorf("findHeadEnd(%q) = %d; want %d", in, got, want)
		}
	}
}

// run feeds chunks through a rewriter and concatenates the output.
func run(t *testing.T, chunks ...string) (string, bool) {
	t.Helper()
	r := NewRewriter([]byte("<X>"))
	var out bytes.Buffer
	for i, c := range chunks {
		b, changed := r.Write([]byte(c), i == len(chunks)-1)
		if !changed && string(b) != c {
			t.Fatalf("chunk %d: changed=false but output differs", i)
		}
		out.Write(b)
	}
	if !r.Done() {
		t.Fatalf("rewriter not done at end of stream")
	}
	return out.String(), r.Injected
}

func TestRewriter(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
		want   string
		inj    bool
	}{
		{"single chunk", []string{"<!doctype html><html><head><title>x</title></head></html>"},
			"<!doctype html><html><head><X><title>x</title></head></html>", true},
		{"split tag", []string{"<html><he", "ad><title>", "x</title>"}, "<html><head><X><title>x</title>", true},
		{"split before attrs end", []string{`<html><head la`, `ng="en">body`}, `<html><head lang="en"><X>body`, true},
		{"split at <", []string{"<html><", "head>", "rest"}, "<html><head><X>rest", true},
		{"header is not head", []string{"<body><header>x</header>"}, "<body><header>x</header>", false},
		{"only first head", []string{"<head></head><head>"}, "<head><X></head><head>", true},
		{"no head, carry flushed at eos", []string{"<html><body>a<b", "r"}, "<html><body>a<br", false},
		{"empty chunks", []string{"", "<head>", ""}, "<head><X>", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, inj := run(t, c.chunks...)
			if got != c.want || inj != c.inj {
				t.Fatalf("got %q injected=%v; want %q injected=%v", got, inj, c.want, c.inj)
			}
		})
	}
}

func TestRewriterWindow(t *testing.T) {
	r := NewRewriter([]byte("<X>"))
	big := strings.Repeat("a", HeadWindow+1)
	if out, changed := r.Write([]byte(big), false); changed || len(out) != len(big) {
		t.Fatalf("first chunk should pass through unchanged")
	}
	if !r.Done() {
		t.Fatalf("should give up after the head window")
	}
	if out, changed := r.Write([]byte("<head>"), true); changed || string(out) != "<head>" {
		t.Fatalf("after giving up, chunks must pass through: %q", out)
	}
	if r.Injected {
		t.Fatalf("must not inject past the window")
	}
}

func TestRewriterPassThroughAfterInjection(t *testing.T) {
	r := NewRewriter([]byte("<X>"))
	r.Write([]byte("<head>"), false)
	in := []byte("<p>more</p>")
	out, changed := r.Write(in, false)
	if changed || !bytes.Equal(out, in) {
		t.Fatalf("expected untouched chunk, got %q changed=%v", out, changed)
	}
}

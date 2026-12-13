package beacon

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestNormalizeHost(t *testing.T) {
	cases := map[string]string{
		"My.EXAMPLE.com":     "my.example.com",
		"my.example.com:443": "my.example.com",
		"my.example.com.":    "my.example.com",
		"[::1]:8443":         "[::1]",
		"":                   "",
	}
	for in, want := range cases {
		if got := NormalizeHost(in); got != want {
			t.Errorf("NormalizeHost(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestNormalizeEdge(t *testing.T) {
	cases := map[string]string{"tunnel": "tunnel", " CDN ": "cdn", "": "unknown", "a b": "unknown", `x"y`: "unknown"}
	for in, want := range cases {
		if got := NormalizeEdge(in); got != want {
			t.Errorf("NormalizeEdge(%q) = %q; want %q", in, got, want)
		}
	}
}

const sample = `{"meta":{"sdk":{"name":"rum-injector-mini","version":"1"},"page":{"url":"https://My.example.com:443/apps/files?x=<y>"},
"user":{"attributes":{"country":"DE","edge":"cdn"}},"session":{"id":"abc"}},
"events":[{"name":"faro.performance.navigation","attributes":{"ttfb":"120"}}],
"traces":{"resourceSpans":[{"scopeSpans":[{"spans":[{"startTimeUnixNano":"1765670000123456789","n":12345678901234567890}]}]}]}}`

func TestRewrite(t *testing.T) {
	out, err := Rewrite([]byte(sample), "my.example.com", "tunnel")
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, `"edge":"tunnel"`) || strings.Contains(s, "country") {
		t.Fatalf("edge not stamped or country kept: %s", s)
	}
	if !strings.Contains(s, `12345678901234567890`) || !strings.Contains(s, `"1765670000123456789"`) {
		t.Fatalf("numbers must be preserved verbatim: %s", s)
	}
	if !strings.Contains(s, `x=<y>`) {
		t.Fatalf("HTML must not be escaped: %s", s)
	}
	var v map[string]any
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("output is not JSON: %v", err)
	}
}

func TestRewriteCreatesAttributes(t *testing.T) {
	out, err := Rewrite([]byte(`{"meta":{"page":{"url":"https://a.example/"}}}`), "a.example", "unknown")
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"meta":{"page":{"url":"https://a.example/"},"user":{"attributes":{"edge":"unknown"}}}}`; string(out) != want {
		t.Fatalf("got %s want %s", out, want)
	}
}

func TestRewriteErrors(t *testing.T) {
	cases := []struct {
		name, body string
		want       error
	}{
		{"other host", `{"meta":{"page":{"url":"https://evil.example/"}}}`, ErrHostMismatch},
		{"suffix trick", `{"meta":{"page":{"url":"https://my.example.com.evil.example/"}}}`, ErrHostMismatch},
		{"not json", `nope`, ErrInvalid},
		{"no meta", `{"events":[]}`, ErrInvalid},
		{"no url", `{"meta":{"page":{}}}`, ErrInvalid},
		{"bad scheme", `{"meta":{"page":{"url":"javascript:alert(1)"}}}`, ErrInvalid},
		{"array", `[]`, ErrInvalid},
		{"too large", `{"x":"` + strings.Repeat("a", MaxSize) + `"}`, ErrTooLarge},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Rewrite([]byte(c.body), "my.example.com", "tunnel"); !errors.Is(err, c.want) {
				t.Fatalf("err = %v; want %v", err, c.want)
			}
		})
	}
}

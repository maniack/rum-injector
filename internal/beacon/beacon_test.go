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

func TestRewriteStampsTraces(t *testing.T) {
	in := `{"meta":{"page":{"url":"https://a.example/"}},"traces":{"resourceSpans":[
{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"rum"}},{"key":"rum.edge","value":{"stringValue":"forged"}}]},
 "scopeSpans":[{"spans":[{"name":"documentLoad","attributes":[{"key":"rum.edge","value":{"stringValue":"forged"}},{"key":"url.full","value":{"stringValue":"https://a.example/"}}]}]}]},
{"scopeSpans":[{"spans":[{"name":"fetch"}]}]}]}}`
	out, err := Rewrite([]byte(in), "a.example", "tunnel")
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Traces struct {
			ResourceSpans []struct {
				Resource struct {
					Attributes []struct {
						Key   string
						Value struct{ StringValue string }
					}
				}
				ScopeSpans []struct {
					Spans []struct {
						Attributes []struct{ Key string }
					}
				}
			}
		}
	}
	if err := json.Unmarshal(out, &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Traces.ResourceSpans) != 2 {
		t.Fatalf("resourceSpans lost: %s", out)
	}
	for i, rs := range p.Traces.ResourceSpans {
		n := 0
		for _, a := range rs.Resource.Attributes {
			if a.Key == EdgeAttr {
				n++
				if a.Value.StringValue != "tunnel" {
					t.Errorf("rs[%d] rum.edge = %q", i, a.Value.StringValue)
				}
			}
		}
		if n != 1 {
			t.Errorf("rs[%d] has %d rum.edge resource attributes: %s", i, n, out)
		}
		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				for _, a := range sp.Attributes {
					if a.Key == EdgeAttr {
						t.Errorf("span-level rum.edge kept: %s", out)
					}
				}
			}
		}
	}
	if !strings.Contains(string(out), `"service.name"`) || !strings.Contains(string(out), `"url.full"`) {
		t.Fatalf("other attributes dropped: %s", out)
	}
}

func TestRewriteIgnoresMalformedTraces(t *testing.T) {
	for _, tr := range []string{`null`, `"x"`, `{"resourceSpans":"x"}`, `{"resourceSpans":[1,{"resource":"x","scopeSpans":[{"spans":[{"attributes":"x"}]}]}]}`} {
		if _, err := Rewrite([]byte(`{"meta":{"page":{"url":"https://a.example/"}},"traces":`+tr+`}`), "a.example", "e"); err != nil {
			t.Errorf("traces=%s: %v", tr, err)
		}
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

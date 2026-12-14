package extproc

import (
	"bytes"
	"compress/gzip"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	filterv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"

	"github.com/maniack/rum-injector/internal/assets"
	"github.com/maniack/rum-injector/internal/config"
	"github.com/maniack/rum-injector/internal/metrics"
)

type fakeFwd struct{ got [][]byte }

func (f *fakeFwd) Enqueue(b []byte) { f.got = append(f.got, b) }

func newServer(t *testing.T) (*Server, *fakeFwd) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sdk"), 0o755); err != nil {
		t.Fatal(err)
	}
	mini := "MINI('</script>');" + strings.Repeat(" /*pad*/", 50)
	_ = os.WriteFile(filepath.Join(dir, "m.js"), []byte(mini), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "sdk", "faro-web-sdk-2.16.0.iife.js"), []byte(strings.Repeat("faro;", 100)), 0o644)
	set, err := assets.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	pol, err := config.NewPolicy("my.example.com,kb.example.com", true, 100, config.File{Hosts: map[string]config.HostOverride{
		"my.example.com": {ExcludePaths: []string{"/remote.php/"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeFwd{}
	return &Server{
		Policy: pol, Assets: set, Forwarder: f, EdgeHeader: "x-rum-edge", Env: "prod",
		Metrics: metrics.New(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, f
}

func hdrs(eos bool, kv ...string) *extprocv3.HttpHeaders {
	m := &corev3.HeaderMap{}
	for i := 0; i+1 < len(kv); i += 2 {
		m.Headers = append(m.Headers, &corev3.HeaderValue{Key: kv[i], RawValue: []byte(kv[i+1])})
	}
	return &extprocv3.HttpHeaders{Headers: m, EndOfStream: eos}
}

func reqHeaders(st *stream, s *Server, eos bool, kv ...string) *extprocv3.ProcessingResponse {
	r, _ := s.handle(st, &extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestHeaders{RequestHeaders: hdrs(eos, kv...)}})
	return r
}

func respHeaders(st *stream, s *Server, kv ...string) *extprocv3.ProcessingResponse {
	r, _ := s.handle(st, &extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseHeaders{ResponseHeaders: hdrs(false, kv...)}})
	return r
}

func respBody(st *stream, s *Server, body string, eos bool) *extprocv3.ProcessingResponse {
	r, _ := s.handle(st, &extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseBody{
		ResponseBody: &extprocv3.HttpBody{Body: []byte(body), EndOfStream: eos}}})
	return r
}

func removed(r *extprocv3.ProcessingResponse) []string {
	var c *extprocv3.CommonResponse
	switch v := r.Response.(type) {
	case *extprocv3.ProcessingResponse_RequestHeaders:
		c = v.RequestHeaders.GetResponse()
	case *extprocv3.ProcessingResponse_ResponseHeaders:
		c = v.ResponseHeaders.GetResponse()
	}
	return c.GetHeaderMutation().GetRemoveHeaders()
}

func TestHTMLInjection(t *testing.T) {
	s, _ := newServer(t)
	st := &stream{}
	r := reqHeaders(st, s, true, ":authority", "my.example.com:443", ":path", "/apps/files", ":method", "GET",
		"accept", "text/html,application/xhtml+xml", "accept-encoding", "gzip, br", "x-rum-edge", "cdn")
	if got := removed(r); !slices.Contains(got, "accept-encoding") || !slices.Contains(got, "x-rum-edge") {
		t.Fatalf("request mutation = %v", got)
	}
	if r.ModeOverride.GetResponseHeaderMode() != filterv3.ProcessingMode_SEND {
		t.Fatalf("response headers must be sent for HTML candidates")
	}

	r = respHeaders(st, s, ":status", "200", "content-type", "text/html; charset=utf-8", "content-length", "100",
		"content-security-policy", "script-src 'nonce-N1' 'strict-dynamic'")
	if !slices.Contains(removed(r), "content-length") {
		t.Fatalf("content-length must be removed")
	}
	if r.ModeOverride.GetResponseBodyMode() != filterv3.ProcessingMode_STREAMED {
		t.Fatalf("body must be streamed")
	}

	var out bytes.Buffer
	for i, c := range []string{"<html><he", "ad><title>t</title>", "</head></html>"} {
		r := respBody(st, s, c, i == 2)
		bm := r.GetResponseBody().GetResponse().GetBodyMutation()
		switch {
		case bm == nil:
			out.WriteString(c)
		case bm.GetClearBody():
		default:
			out.Write(bm.GetBody())
		}
	}
	want := `<html><head><script nonce="N1">window.__rumCfg={env:"prod",faro:1,sr:100};MINI('<\/script>');`
	if !strings.HasPrefix(out.String(), want) || !strings.HasSuffix(out.String(), "</script><title>t</title></head></html>") {
		t.Fatalf("body = %q", out.String())
	}
}

func TestResponseSkips(t *testing.T) {
	cases := map[string][]string{
		"status":   {":status", "404", "content-type", "text/html"},
		"encoded":  {":status", "200", "content-type", "text/html", "content-encoding", "gzip"},
		"not_html": {":status", "200", "content-type", "application/json"},
		"opt_out":  {":status", "200", "content-type", "text/html", "x-rum", "off"},
	}
	for name, kv := range cases {
		t.Run(name, func(t *testing.T) {
			s, _ := newServer(t)
			st := &stream{}
			reqHeaders(st, s, true, ":authority", "kb.example.com", ":path", "/", "accept", "text/html")
			r := respHeaders(st, s, kv...)
			if r.ModeOverride != nil {
				t.Fatalf("no body processing expected")
			}
			if name == "opt_out" && !slices.Contains(removed(r), "x-rum") {
				t.Fatalf("x-rum must not reach the browser")
			}
			if b := respBody(st, s, "<head>", true); b.GetResponseBody().GetResponse() != nil {
				t.Fatalf("body must pass through")
			}
		})
	}
}

func TestRequestSkips(t *testing.T) {
	cases := map[string][]string{
		"host disabled": {":authority", "other.example", ":path", "/", "accept", "text/html"},
		"static":        {":authority", "kb.example.com", ":path", "/app.js", "accept", "*/*"},
		"excluded":      {":authority", "my.example.com", ":path", "/remote.php/dav", "accept", "text/html"},
	}
	for name, kv := range cases {
		t.Run(name, func(t *testing.T) {
			s, _ := newServer(t)
			st := &stream{}
			r := reqHeaders(st, s, true, kv...)
			if r.ModeOverride.GetResponseHeaderMode() != filterv3.ProcessingMode_SKIP {
				t.Fatalf("response must be skipped, got %v", r.ModeOverride)
			}
			if slices.Contains(removed(r), "accept-encoding") {
				t.Fatalf("accept-encoding must be kept")
			}
		})
	}
}

func TestAssets(t *testing.T) {
	s, _ := newServer(t)
	r := reqHeaders(&stream{}, s, true, ":authority", "kb.example.com", ":path", "/__rum/m.js?v=1", ":method", "GET", "accept-encoding", "br, gzip;q=0.8")
	ir := r.GetImmediateResponse()
	if ir.GetStatus().GetCode() != 200 {
		t.Fatalf("status %v", ir.GetStatus())
	}
	set := map[string]string{}
	for _, h := range ir.GetHeaders().GetSetHeaders() {
		set[h.GetHeader().GetKey()] = string(h.GetHeader().GetRawValue())
	}
	if set["Content-Encoding"] != "gzip" || set["Cache-Control"] != "public, max-age=3600" {
		t.Fatalf("headers %v", set)
	}
	zr, err := gzip.NewReader(bytes.NewReader(ir.GetBody()))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	if !strings.HasPrefix(string(plain), "MINI('</script>')") {
		t.Fatalf("served m.js must be the raw bundle, got %q", plain[:20])
	}

	r = reqHeaders(&stream{}, s, true, ":authority", "kb.example.com", ":path", "/__rum/sdk/faro-web-sdk-2.16.0.iife.js", ":method", "GET")
	ir = r.GetImmediateResponse()
	if ir.GetStatus().GetCode() != 200 || !strings.HasPrefix(string(ir.GetBody()), "faro;") {
		t.Fatalf("sdk not served plain without gzip: %v", ir.GetStatus())
	}
	if got := reqHeaders(&stream{}, s, true, ":authority", "kb.example.com", ":path", "/__rum/nope", ":method", "GET"); got.GetImmediateResponse().GetStatus().GetCode() != 404 {
		t.Fatalf("unknown asset must 404")
	}
	if got := reqHeaders(&stream{}, s, true, ":authority", "kb.example.com", ":path", "/__rum/m.js", ":method", "POST"); got.GetImmediateResponse().GetStatus().GetCode() != 405 {
		t.Fatalf("POST asset must 405")
	}
}

func TestCollect(t *testing.T) {
	s, f := newServer(t)
	st := &stream{}
	r := reqHeaders(st, s, false, ":authority", "kb.example.com", ":path", "/__rum/collect", ":method", "POST", "x-rum-edge", "tunnel")
	if r.ModeOverride.GetRequestBodyMode() != filterv3.ProcessingMode_BUFFERED {
		t.Fatalf("collect body must be buffered")
	}
	body := `{"meta":{"page":{"url":"https://kb.example.com/doc/x"},"user":{"attributes":{"country":"DE","edge":"cdn"}}}}`
	r, _ = s.handle(st, &extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestBody{
		RequestBody: &extprocv3.HttpBody{Body: []byte(body), EndOfStream: true}}})
	if r.GetImmediateResponse().GetStatus().GetCode() != 202 {
		t.Fatalf("want 202, got %v", r.GetImmediateResponse().GetStatus())
	}
	if len(f.got) != 1 || !strings.Contains(string(f.got[0]), `"edge":"tunnel"`) || strings.Contains(string(f.got[0]), "country") {
		t.Fatalf("forwarded %q", f.got)
	}

	st = &stream{}
	reqHeaders(st, s, false, ":authority", "kb.example.com", ":path", "/__rum/collect", ":method", "POST")
	r, _ = s.handle(st, &extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestBody{
		RequestBody: &extprocv3.HttpBody{Body: []byte(`{"meta":{"page":{"url":"https://evil.example/"}}}`), EndOfStream: true}}})
	if r.GetImmediateResponse().GetStatus().GetCode() != 403 || len(f.got) != 1 {
		t.Fatalf("forged page_url must be rejected")
	}

	if r := reqHeaders(&stream{}, s, true, ":authority", "kb.example.com", ":path", "/__rum/collect", ":method", "GET"); r.GetImmediateResponse().GetStatus().GetCode() != 405 {
		t.Fatalf("GET collect must 405")
	}
	if r := reqHeaders(&stream{}, s, true, ":authority", "kb.example.com", ":path", "/__rum/collect", ":method", "POST"); r.GetImmediateResponse().GetStatus().GetCode() != 400 {
		t.Fatalf("empty collect must 400")
	}
}

type fakeStream struct {
	grpc.ServerStream
	end error
}

func (f *fakeStream) Recv() (*extprocv3.ProcessingRequest, error) { return nil, f.end }
func (f *fakeStream) Send(*extprocv3.ProcessingResponse) error    { return nil }

func TestStreamsEnded(t *testing.T) {
	s, _ := newServer(t)
	for _, end := range []error{io.EOF, status.Error(codes.Canceled, "reset"), status.Error(codes.Unavailable, "x")} {
		_ = s.Process(&fakeStream{end: end})
	}
	for how, want := range map[string]float64{"half_close": 1, "canceled": 1, "error": 1} {
		var m dto.Metric
		if err := s.Metrics.StreamsEnded.WithLabelValues(how).Write(&m); err != nil {
			t.Fatal(err)
		}
		if got := m.GetCounter().GetValue(); got != want {
			t.Errorf("streams_ended{how=%q} = %v; want %v", how, got, want)
		}
	}
}

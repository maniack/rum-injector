// Package extproc implements the Envoy External Processing service: it
// injects the RUM collector into HTML responses and answers /__rum/* itself.
package extproc

import (
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	filterv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/maniack/rum-injector/internal/assets"
	"github.com/maniack/rum-injector/internal/beacon"
	"github.com/maniack/rum-injector/internal/config"
	"github.com/maniack/rum-injector/internal/inject"
	"github.com/maniack/rum-injector/internal/metrics"
)

const collectPath = assets.Prefix + "collect"

// Enqueuer accepts rewritten beacons for asynchronous forwarding.
type Enqueuer interface{ Enqueue([]byte) }

// Server is the ext_proc gRPC service.
type Server struct {
	extprocv3.UnimplementedExternalProcessorServer

	Policy     *config.Policy
	Assets     *assets.Set
	Forwarder  Enqueuer
	EdgeHeader string // lowercase request header set by the gateway
	Env        string // Faro app environment reported by the collector
	Metrics    *metrics.Metrics
	Log        *slog.Logger
}

type kind int

const (
	kindNone kind = iota
	kindHTML
	kindCollect
)

type stream struct {
	kind kind
	host string
	edge string
	cfg  config.Host
	rw   *inject.Rewriter
}

// Process handles one HTTP request's ext_proc stream.
func (s *Server) Process(srv extprocv3.ExternalProcessor_ProcessServer) error {
	s.Metrics.Streams.Inc()
	defer s.Metrics.Streams.Dec()
	st := &stream{}
	for {
		req, err := srv.Recv()
		if errors.Is(err, io.EOF) {
			s.Metrics.StreamsEnded.WithLabelValues("half_close").Inc()
			return nil
		}
		if err != nil {
			if status.Code(err) == codes.Canceled {
				s.Metrics.StreamsEnded.WithLabelValues("canceled").Inc()
				return nil
			}
			s.Metrics.StreamsEnded.WithLabelValues("error").Inc()
			return err
		}
		start := time.Now()
		resp, phase := s.handle(st, req)
		s.Metrics.MessageDuration.WithLabelValues(phase).Observe(time.Since(start).Seconds())
		if err := srv.Send(resp); err != nil {
			return err
		}
	}
}

func (s *Server) handle(st *stream, req *extprocv3.ProcessingRequest) (*extprocv3.ProcessingResponse, string) {
	switch r := req.Request.(type) {
	case *extprocv3.ProcessingRequest_RequestHeaders:
		return s.onRequestHeaders(st, r.RequestHeaders), "request_headers"
	case *extprocv3.ProcessingRequest_RequestBody:
		return s.onRequestBody(st, r.RequestBody), "request_body"
	case *extprocv3.ProcessingRequest_ResponseHeaders:
		return s.onResponseHeaders(st, r.ResponseHeaders), "response_headers"
	case *extprocv3.ProcessingRequest_ResponseBody:
		return s.onResponseBody(st, r.ResponseBody), "response_body"
	case *extprocv3.ProcessingRequest_RequestTrailers:
		return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_RequestTrailers{
			RequestTrailers: &extprocv3.TrailersResponse{}}}, "request_trailers"
	case *extprocv3.ProcessingRequest_ResponseTrailers:
		return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ResponseTrailers{
			ResponseTrailers: &extprocv3.TrailersResponse{}}}, "response_trailers"
	default:
		return &extprocv3.ProcessingResponse{}, "unknown"
	}
}

// headerMap flattens Envoy's header list; first value wins.
func headerMap(h *corev3.HeaderMap) map[string]string {
	out := map[string]string{}
	for _, hv := range h.GetHeaders() {
		k := strings.ToLower(hv.GetKey())
		if _, ok := out[k]; ok {
			continue
		}
		if len(hv.GetRawValue()) > 0 {
			out[k] = string(hv.GetRawValue())
		} else {
			out[k] = hv.GetValue()
		}
	}
	return out
}

func (s *Server) onRequestHeaders(st *stream, rh *extprocv3.HttpHeaders) *extprocv3.ProcessingResponse {
	h := headerMap(rh.GetHeaders())
	authority := h[":authority"]
	if authority == "" {
		authority = h["host"]
	}
	host := beacon.NormalizeHost(authority)
	path := h[":path"]
	if path == "" {
		path = "/"
	}

	// The gateway's edge header never travels upstream.
	var remove []string
	if _, ok := h[s.EdgeHeader]; ok {
		remove = append(remove, s.EdgeHeader)
	}
	skipResponse := &filterv3.ProcessingMode{ResponseHeaderMode: filterv3.ProcessingMode_SKIP}

	if !s.Policy.Enabled(host) {
		s.Metrics.Requests.WithLabelValues("host_disabled").Inc()
		return requestHeaders(remove, skipResponse)
	}

	if strings.HasPrefix(path, assets.Prefix) {
		return s.onRUMPath(st, h, rh.GetEndOfStream(), host, path, remove)
	}

	if !strings.Contains(h["accept"], "text/html") {
		s.Metrics.Requests.WithLabelValues("static").Inc()
		return requestHeaders(remove, skipResponse)
	}
	cfg := s.Policy.For(host)
	if cfg.Excluded(path) {
		s.Metrics.Requests.WithLabelValues("excluded").Inc()
		return requestHeaders(remove, skipResponse)
	}
	s.Metrics.Requests.WithLabelValues("html").Inc()
	st.kind, st.host, st.cfg = kindHTML, host, cfg
	// The body must reach us uncompressed; Envoy's compressor (ordered before
	// ext_proc) recompresses after the injection. Only document navigations
	// lose upstream compression; JS/CSS/API keep theirs.
	remove = append(remove, "accept-encoding")
	return requestHeaders(remove, &filterv3.ProcessingMode{ResponseHeaderMode: filterv3.ProcessingMode_SEND})
}

func (s *Server) onRUMPath(st *stream, h map[string]string, eos bool, host, path string, remove []string) *extprocv3.ProcessingResponse {
	method := h[":method"]
	clean := path
	if i := strings.IndexByte(clean, '?'); i >= 0 {
		clean = clean[:i]
	}
	if clean == collectPath {
		if method != "POST" {
			s.Metrics.Requests.WithLabelValues("bad_method").Inc()
			return immediate(405, nil, nil, "Allow", "POST")
		}
		if eos {
			s.Metrics.Requests.WithLabelValues("collect").Inc()
			s.Metrics.Beacons.WithLabelValues("invalid").Inc()
			return immediate(400, nil, nil)
		}
		s.Metrics.Requests.WithLabelValues("collect").Inc()
		st.kind, st.host, st.edge = kindCollect, host, beacon.NormalizeEdge(h[s.EdgeHeader])
		return requestHeaders(remove, &filterv3.ProcessingMode{
			RequestBodyMode:    filterv3.ProcessingMode_BUFFERED,
			ResponseHeaderMode: filterv3.ProcessingMode_SKIP,
		})
	}
	if method != "GET" && method != "HEAD" {
		s.Metrics.Requests.WithLabelValues("bad_method").Inc()
		return immediate(405, nil, nil, "Allow", "GET, HEAD")
	}
	f, ok := s.Assets.Lookup(clean)
	if !ok {
		s.Metrics.Requests.WithLabelValues("asset_not_found").Inc()
		return immediate(404, nil, nil)
	}
	s.Metrics.Requests.WithLabelValues("asset").Inc()
	body := f.Body
	hdrs := []string{"Content-Type", f.ContentType, "Cache-Control", f.CacheControl, "X-Content-Type-Options", "nosniff"}
	if f.Gzip != nil {
		hdrs = append(hdrs, "Vary", "Accept-Encoding")
		if acceptsGzip(h["accept-encoding"]) {
			body = f.Gzip
			hdrs = append(hdrs, "Content-Encoding", "gzip")
		}
	}
	// HEAD: Envoy drops the body of a local reply and keeps its length.
	return immediate(200, body, nil, hdrs...)
}

func acceptsGzip(ae string) bool {
	for _, part := range strings.Split(ae, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		params = strings.ReplaceAll(params, " ", "")
		return params != "q=0" && params != "q=0.0" && params != "q=0.00" && params != "q=0.000"
	}
	return false
}

func (s *Server) onRequestBody(st *stream, b *extprocv3.HttpBody) *extprocv3.ProcessingResponse {
	if st.kind != kindCollect {
		return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_RequestBody{
			RequestBody: &extprocv3.BodyResponse{}}}
	}
	out, err := beacon.Rewrite(b.GetBody(), st.host, st.edge)
	switch {
	case errors.Is(err, beacon.ErrTooLarge):
		s.Metrics.Beacons.WithLabelValues("too_large").Inc()
		return immediate(413, nil, nil)
	case errors.Is(err, beacon.ErrHostMismatch):
		s.Metrics.Beacons.WithLabelValues("host_mismatch").Inc()
		return immediate(403, nil, nil)
	case err != nil:
		s.Metrics.Beacons.WithLabelValues("invalid").Inc()
		return immediate(400, nil, nil)
	}
	s.Metrics.Beacons.WithLabelValues("accepted").Inc()
	s.Forwarder.Enqueue(out)
	return immediate(202, nil, nil)
}

func (s *Server) onResponseHeaders(st *stream, rh *extprocv3.HttpHeaders) *extprocv3.ProcessingResponse {
	if st.kind != kindHTML {
		return responseHeaders(nil, nil)
	}
	h := headerMap(rh.GetHeaders())
	var remove []string
	if _, ok := h["x-rum"]; ok {
		remove = append(remove, "x-rum")
	}
	skip := func(reason string) *extprocv3.ProcessingResponse {
		s.Metrics.Responses.WithLabelValues(reason).Inc()
		st.kind = kindNone
		return responseHeaders(remove, nil)
	}
	switch {
	case h[":status"] != "200":
		return skip("status")
	case h["content-encoding"] != "":
		return skip("encoded")
	case !strings.Contains(strings.ToLower(h["content-type"]), "text/html"):
		return skip("not_html")
	case strings.EqualFold(strings.TrimSpace(h["x-rum"]), "off"):
		return skip("opt_out")
	case rh.GetEndOfStream():
		return skip("no_body")
	}
	mode, nonce := inject.CSPMode(h["content-security-policy"])
	s.Metrics.Responses.WithLabelValues(mode.String()).Inc()
	tag := inject.Tag(mode, nonce, inject.PageConfig{Env: s.Env, FullFaro: st.cfg.FullFaro, SamplePercent: st.cfg.SamplePercent}, s.Assets.InlineJS)
	st.rw = inject.NewRewriter(tag)
	// The body grows; HTTP/1.1 falls back to chunked.
	remove = append(remove, "content-length")
	return responseHeaders(remove, &filterv3.ProcessingMode{
		ResponseHeaderMode: filterv3.ProcessingMode_SEND,
		ResponseBodyMode:   filterv3.ProcessingMode_STREAMED,
	})
}

func (s *Server) onResponseBody(st *stream, b *extprocv3.HttpBody) *extprocv3.ProcessingResponse {
	resp := &extprocv3.BodyResponse{}
	if st.rw != nil {
		wasDone := st.rw.Done()
		out, changed := st.rw.Write(b.GetBody(), b.GetEndOfStream())
		if changed {
			m := &extprocv3.BodyMutation{}
			if len(out) == 0 {
				m.Mutation = &extprocv3.BodyMutation_ClearBody{ClearBody: true}
			} else {
				m.Mutation = &extprocv3.BodyMutation_Body{Body: out}
			}
			resp.Response = &extprocv3.CommonResponse{BodyMutation: m}
		}
		if !wasDone && st.rw.Done() {
			if st.rw.Injected {
				s.Metrics.Injections.WithLabelValues("injected").Inc()
			} else {
				s.Metrics.Injections.WithLabelValues("head_not_found").Inc()
				s.Log.Debug("head not found", "host", st.host)
			}
		}
	}
	return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ResponseBody{ResponseBody: resp}}
}

func mutation(remove []string, set []string) *extprocv3.HeaderMutation {
	if len(remove) == 0 && len(set) == 0 {
		return nil
	}
	m := &extprocv3.HeaderMutation{RemoveHeaders: remove}
	for i := 0; i+1 < len(set); i += 2 {
		m.SetHeaders = append(m.SetHeaders, &corev3.HeaderValueOption{
			Header:       &corev3.HeaderValue{Key: set[i], RawValue: []byte(set[i+1])},
			AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
		})
	}
	return m
}

func common(remove []string) *extprocv3.CommonResponse {
	if m := mutation(remove, nil); m != nil {
		return &extprocv3.CommonResponse{HeaderMutation: m}
	}
	return nil
}

func requestHeaders(remove []string, mode *filterv3.ProcessingMode) *extprocv3.ProcessingResponse {
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_RequestHeaders{
			RequestHeaders: &extprocv3.HeadersResponse{Response: common(remove)}},
		ModeOverride: mode,
	}
}

func responseHeaders(remove []string, mode *filterv3.ProcessingMode) *extprocv3.ProcessingResponse {
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_ResponseHeaders{
			ResponseHeaders: &extprocv3.HeadersResponse{Response: common(remove)}},
		ModeOverride: mode,
	}
}

// immediate answers the request locally; set is key/value pairs.
func immediate(code int, body []byte, remove []string, set ...string) *extprocv3.ProcessingResponse {
	return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ImmediateResponse{
		ImmediateResponse: &extprocv3.ImmediateResponse{
			Status:  &typev3.HttpStatus{Code: typev3.StatusCode(code)},
			Headers: mutation(remove, set),
			Body:    body,
			Details: "rum_injector",
		}}}
}

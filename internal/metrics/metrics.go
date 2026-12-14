// Package metrics defines the injector's Prometheus metrics.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Metrics groups all collectors. Labels are low-cardinality by construction:
// no host, path or edge values.
type Metrics struct {
	Registry *prometheus.Registry

	// Requests counts request-header decisions:
	// host_disabled | static | html | excluded | asset | asset_not_found | collect | bad_method.
	Requests *prometheus.CounterVec
	// Responses counts response-header decisions for HTML candidates:
	// status | encoded | not_html | opt_out | no_body | inline | inline_nonce | external.
	Responses *prometheus.CounterVec
	// Injections counts finished streams that were set up for injection:
	// injected | head_not_found.
	Injections *prometheus.CounterVec
	// Beacons counts collect results:
	// accepted | invalid | host_mismatch | too_large | queue_full | forwarded | upstream_error.
	Beacons *prometheus.CounterVec
	// MessageDuration is the server-side time to answer one ext_proc message.
	MessageDuration *prometheus.HistogramVec
	// Streams is the number of open ext_proc streams.
	Streams prometheus.Gauge
	// StreamsEnded counts how ext_proc streams ended:
	// half_close (Envoy closed gracefully, see ext_proc_graceful_grpc_close) |
	// canceled (Envoy reset it, the default) | error.
	StreamsEnded *prometheus.CounterVec
}

// New registers everything on a fresh registry with Go/process collectors.
func New() *Metrics {
	r := prometheus.NewRegistry()
	r.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	m := &Metrics{
		Registry: r,
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rum_injector_requests_total", Help: "Request-header decisions.",
		}, []string{"decision"}),
		Responses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rum_injector_responses_total", Help: "Response-header decisions for HTML candidates.",
		}, []string{"decision"}),
		Injections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rum_injector_injections_total", Help: "Outcome of streams set up for injection.",
		}, []string{"result"}),
		Beacons: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rum_injector_beacons_total", Help: "Collect requests and forwarding results.",
		}, []string{"result"}),
		MessageDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "rum_injector_message_duration_seconds",
			Help:    "Server-side time to answer one ext_proc message.",
			Buckets: []float64{.00005, .0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .1, .2},
		}, []string{"phase"}),
		Streams: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "rum_injector_streams", Help: "Open ext_proc streams.",
		}),
		StreamsEnded: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rum_injector_streams_ended_total", Help: "How ext_proc streams ended.",
		}, []string{"how"}),
	}
	r.MustRegister(m.Requests, m.Responses, m.Injections, m.Beacons, m.MessageDuration, m.Streams, m.StreamsEnded)
	return m
}

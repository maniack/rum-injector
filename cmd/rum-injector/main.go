// Command rum-injector is an Envoy External Processing (ext_proc) service that
// injects a RUM collector into HTML responses and serves /__rum/* itself.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"

	"github.com/maniack/rum-injector/internal/assets"
	"github.com/maniack/rum-injector/internal/beacon"
	"github.com/maniack/rum-injector/internal/config"
	"github.com/maniack/rum-injector/internal/extproc"
	"github.com/maniack/rum-injector/internal/inject"
	"github.com/maniack/rum-injector/internal/metrics"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		grpcAddr     = flag.String("grpc-bind-address", ":9001", "ext_proc gRPC listen address")
		metricsAddr  = flag.String("metrics-bind-address", ":8080", "Prometheus /metrics listen address")
		healthAddr   = flag.String("health-probe-bind-address", ":8081", "/healthz and /readyz listen address")
		collectorURL = flag.String("collector-url", "", "Faro receiver URL beacons are forwarded to (required)")
		assetsDir    = flag.String("assets-dir", "/assets", "directory with m.js and sdk/*.js")
		configPath   = flag.String("config", "", "optional YAML file with per-host overrides")
		hosts        = flag.String("hosts", "", `comma-separated hostnames to instrument, or "*" for all (required)`)
		edgeHeader   = flag.String("edge-header", "x-rum-edge", "request header the gateway sets to its edge label")
		environment  = flag.String("environment", "prod", "Faro app environment the collector reports ([A-Za-z0-9._-])")
		fullFaro     = flag.Bool("full-faro", true, "load the full Faro SDK after load (default for every host)")
		samplePct    = flag.Int("sample-percent", 100, "percent of browser sessions that report (default for every host)")
		queueSize    = flag.Int("forward-queue", 2048, "beacons buffered for forwarding before dropping")
		workers      = flag.Int("forward-workers", 4, "concurrent beacon forwarders")
		fwdTimeout   = flag.Duration("forward-timeout", 5*time.Second, "timeout of one forward to the collector")
		logLevel     = flag.String("log-level", "info", "debug | info | warn | error")
		showVersion  = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}

	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(*logLevel)); err != nil {
		return fmt.Errorf("--log-level: %w", err)
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
	slog.SetDefault(log)

	if *collectorURL == "" {
		return errors.New("--collector-url is required")
	}
	if !inject.EnvPattern.MatchString(*environment) {
		return fmt.Errorf("--environment must match %s", inject.EnvPattern)
	}
	file, err := config.LoadFile(*configPath)
	if err != nil {
		return err
	}
	policy, err := config.NewPolicy(*hosts, *fullFaro, *samplePct, file)
	if err != nil {
		return err
	}
	set, err := assets.Load(*assetsDir)
	if err != nil {
		return err
	}

	m := metrics.New()
	fwd := beacon.NewForwarder(*collectorURL, *queueSize, *workers, *fwdTimeout, log,
		func(r string) { m.Beacons.WithLabelValues(r).Inc() })

	srv := &extproc.Server{
		Policy:     policy,
		Assets:     set,
		Forwarder:  fwd,
		EdgeHeader: strings.ToLower(*edgeHeader),
		Env:        *environment,
		Metrics:    m,
		Log:        log,
	}

	gs := grpc.NewServer(
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 5 * time.Second, PermitWithoutStream: true}),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
	)
	extprocv3.RegisterExternalProcessorServer(gs, srv)
	hs := health.NewServer()
	healthpb.RegisterHealthServer(gs, hs)

	lis, err := net.Listen("tcp", *grpcAddr)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 3)
	go func() { errc <- gs.Serve(lis) }()

	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{}))
	metricsSrv := &http.Server{Addr: *metricsAddr, Handler: metricsMux, ReadHeaderTimeout: 5 * time.Second}
	go func() { errc <- listen(metricsSrv) }()

	healthMux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) }
	healthMux.HandleFunc("/healthz", ok)
	healthMux.HandleFunc("/readyz", ok)
	healthSrv := &http.Server{Addr: *healthAddr, Handler: healthMux, ReadHeaderTimeout: 5 * time.Second}
	go func() { errc <- listen(healthSrv) }()

	log.Info("started", "version", version, "grpc", *grpcAddr, "metrics", *metricsAddr, "health", *healthAddr,
		"hosts", *hosts, "edge_header", srv.EdgeHeader, "collector", *collectorURL, "assets", set.Names())

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err = <-errc:
		log.Error("server failed", "err", err)
	}

	hs.Shutdown()
	done := make(chan struct{})
	go func() { gs.GracefulStop(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		gs.Stop()
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fwd.Close(sctx)
	_ = metricsSrv.Shutdown(sctx)
	_ = healthSrv.Shutdown(sctx)
	return err
}

func listen(s *http.Server) error {
	if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

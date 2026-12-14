# rum-injector

An Envoy [External Processing](https://www.envoyproxy.io/docs/envoy/latest/configuration/http/http_filters/ext_proc_filter)
(ext_proc) service that adds real-user monitoring to every HTML page passing
through a gateway. You don't touch any application config: attach the service once
to a Gateway's `EnvoyExtensionPolicy`, and it handles the rest.

- **Injection.** Right after `<head>`, it inlines the mini collector
  (`web/rum-mini.js`, ~6.5 KB gzip, with web-vitals) so it runs from the first bytes
  of the page. On pages with a CSP nonce, it copies the nonce. If the CSP forbids
  inline scripts, it falls back to `<script src="/__rum/m.js" async>`.
- **`/__rum/*` on every host**, answered by the service itself, so no backend or
  extra routes are needed:
  - `GET /__rum/m.js` serves the mini collector;
  - `GET /__rum/sdk/*.js` serves the full Faro SDK, which loads after `load`;
  - `POST /__rum/collect` takes a beacon and forwards it to the Faro receiver. The
    host in the beacon's `meta.page.url` must match the request host, so other sites
    can't be forged. The service also overwrites `meta.user.attributes.edge` with the
    gateway's label.
- **Fail open.** If the service is down or slow, pages are served unchanged.

## How a request flows

| Request | ext_proc calls | Effect |
|---|---|---|
| host not enabled, or `Accept` without `text/html` (static, API) | request headers | response headers skipped via `mode_override` |
| HTML navigation on an enabled host | request headers, response headers, body chunks (streamed) | `Accept-Encoding` removed on the request, tag inserted after `<head>`, `Content-Length` dropped |
| `/__rum/m.js`, `/__rum/sdk/*` | request headers | immediate response, gzip if accepted |
| `POST /__rum/collect` | request headers, buffered body | immediate `202`, async forward |

Injection happens only on `200`, `text/html`, no `Content-Encoding`, no
`X-RUM: off` response header (the header itself is stripped). `<head>` is searched
for in the first 64 KiB of the body; a tag split across chunks is handled.

## Flags

| Flag | Default | Description |
|---|---|---|
| `--hosts` | (required) | comma-separated hostnames to instrument, or `*` |
| `--collector-url` | (required) | Faro receiver URL, e.g. `http://rum.monitoring.svc:8080/collect` |
| `--edge-header` | `x-rum-edge` | request header the gateway sets to its label |
| `--environment` | `prod` | Faro `meta.app.environment` the collector reports |
| `--full-faro` | `true` | load the full Faro SDK after `load` |
| `--sample-percent` | `100` | percent of browser sessions that report |
| `--config` | | YAML with per-host overrides (below) |
| `--assets-dir` | `/assets` | `m.js` and `sdk/*.js` (baked into the image) |
| `--grpc-bind-address` | `:9001` | ext_proc gRPC (also `grpc.health.v1`) |
| `--metrics-bind-address` | `:8080` | Prometheus `/metrics` |
| `--health-probe-bind-address` | `:8081` | `/healthz`, `/readyz` |
| `--forward-queue` / `--forward-workers` / `--forward-timeout` | `2048` / `4` / `5s` | beacon forwarding |
| `--log-level` | `info` | JSON logs to stderr |

```yaml
# --config
hosts:
  my.example.com:
    excludePaths: ["/api/"]
    samplePercent: 50
    fullFaro: false
```

## Gateway setup (Envoy Gateway)

```yaml
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyExtensionPolicy
metadata: {name: gw-extensions, namespace: envoy-gateway-system}
spec:
  targetRefs: [{group: gateway.networking.k8s.io, kind: Gateway, name: public}]
  extProc:
  - backendRefs: [{name: rum-injector, namespace: monitoring, port: 9001}]   # + ReferenceGrant
    failOpen: true
    messageTimeout: 200ms
    processingMode:
      allowModeOverride: true
      request: {}
      response: {}
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: ClientTrafficPolicy        # the edge label; `set` overwrites any client value
spec:
  headers:
    earlyRequestHeaders:
      set: [{name: x-rum-edge, value: public}]
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyProxy                 # compressor must run after the injection
spec:
  filterOrder:
  - {name: envoy.filters.http.compressor, before: envoy.filters.http.ext_proc}
```

Things to know:
- **Route-level policies.** A route-level `EnvoyExtensionPolicy` replaces the
  gateway one unless it sets `mergeType`. With `mergeType`, the two policies'
  fields merge, but each field is still taken as a whole from one policy. So a
  route policy with its own `lua` keeps the gateway's `extProc`, while a route
  policy with its own `extProc` drops it.
- **`/__rum/*` needs a route.** Envoy Gateway enables ext_proc per route, so
  `/__rum/*` is only seen on hosts where some route covers that path.
- **Ordering with a WAF.** Put the injector before the WAF in the `extProc` list.
  Responses run in reverse order, so the WAF inspects the original page and the
  injection happens last.

### `canceled` ext_proc spans are expected

Envoy marks its `async ...ExternalProcessor.Process egress` span `canceled`
whenever it closes the stream first, and it always does once it has the last
response it needs (`AsyncStreamImpl::closeStream()` tags every client-side
close that way). It is not an error and the service cannot change it: a
server-side close loses the race. To find real ext_proc failures, filter on
`error=true` or watch Envoy's `streams_failed` and `failure_mode_allowed`.

Do not turn on `envoy.reloadable_features.ext_proc_graceful_grpc_close` to
"fix" it. Envoy then half-closes and waits for the service's `OK`
(`rum_injector_streams_ended_total{how="half_close"}`), but the span is still
finished as `canceled` at the half-close. Up to 1.40 it is finished a second
time on the server's close, which duplicates the span and can crash with the
Zipkin tracer (fixed upstream in envoyproxy/envoy#49985, not backported to
1.40).

## What the collector sends

Faro wire format (`meta`, `events`, `measurements`, `traces` as OTLP JSON), so
Grafana Alloy's `faro.receiver` takes it as is:

- `meta.app.name` is `rum` (also the trace `service.name`), `meta.app.environment` comes from `--environment`;
- `meta.page.url` is the current page (checked against the request host);
- `meta.user.attributes.edge` and the `rum.edge` resource attribute of every
  trace are set by the server from `--edge-header` (the page never sends them);
- events:
  - `faro.performance.navigation` (with `pageLoadTime`, `ttfb`, ...);
  - `faro.performance.resource` (network-fetched resources, Faro's attribute names);
  - `rum.page.incomplete` (the page was left or hidden before `load`, with the
    resources still in flight);
- measurements: web-vitals `lcp`, `fcp`, `ttfb`, `inp`;
- traces: a `documentLoad` root span per page view, with `documentFetch` and
  resource spans. After `load`, the full Faro SDK attaches its fetch/XHR spans to
  the same trace.

Sampling is per browser tab session (`sessionStorage`).

## Metrics

- `rum_injector_requests_total{decision}`: `host_disabled`, `static`, `html`,
  `excluded`, `asset`, `asset_not_found`, `collect`, `bad_method`.
- `rum_injector_responses_total{decision}`: `status`, `encoded`, `not_html`,
  `opt_out`, `no_body`, `inline`, `inline_nonce`, `external`.
- `rum_injector_injections_total{result}`: `injected`, `head_not_found`.
- `rum_injector_beacons_total{result}`: `accepted`, `invalid`, `host_mismatch`,
  `too_large`, `queue_full`, `forwarded`, `upstream_error`.
- `rum_injector_message_duration_seconds{phase}`: server-side time per ext_proc
  message.
- `rum_injector_streams`.
- `rum_injector_streams_ended_total{how}`: `half_close` (Envoy closed the
  stream gracefully), `canceled` (Envoy reset it), `error`.

## Development

```sh
go test ./...                 # unit tests
test/e2e/run.sh               # real Envoy 1.40 in docker: injection, CSP, gzip, 600 KB page, collect, fail-open
GRACEFUL=1 test/e2e/run.sh    # same with Envoy's ext_proc_graceful_grpc_close (stream-level only)
docker buildx build --platform linux/amd64 --build-arg VERSION=v0.1.0 -t <registry>/rum-injector:v0.1.0 .
```

`web/` holds the collector source. The image build bundles it with esbuild and
copies the pinned Faro SDK files into `/assets`.

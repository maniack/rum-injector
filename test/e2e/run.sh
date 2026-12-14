#!/usr/bin/env bash
# End-to-end check against a real Envoy (docker) with the ext_proc settings
# Envoy Gateway renders. Usage: test/e2e/run.sh   (needs docker, python3, curl)
# GRACEFUL=1 turns on Envoy's envoy.reloadable_features.ext_proc_graceful_grpc_close
# and checks that every ext_proc stream then ends with a half-close + OK
# instead of a reset (a CANCELLED span).
set -euo pipefail
cd "$(dirname "$0")"
ROOT=../..
OUT=$(mktemp -d)
ENVOY_IMAGE=${ENVOY_IMAGE:-envoyproxy/envoy:v1.40-latest}
GRACEFUL=${GRACEFUL:-0}
echo "--- graceful_grpc_close=$GRACEFUL"
cp envoy.yaml "$OUT/envoy.yaml"
[[ $GRACEFUL == 1 ]] && cat >>"$OUT/envoy.yaml" <<'YAML'
layered_runtime:
  layers:
  - name: static
    static_layer: {envoy.reloadable_features.ext_proc_graceful_grpc_close: true}
YAML
pids=()
cleanup() { for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done; docker rm -f rum-e2e-envoy >/dev/null 2>&1 || true; }
trap cleanup EXIT

[[ -f "$ROOT/web/dist/m.js" ]] || (cd "$ROOT/web" && npm ci --no-audit --no-fund >/dev/null && npm run -s build >/dev/null)
go build -o "$OUT/rum-injector" "$ROOT/cmd/rum-injector"

python3 -I "$PWD/backend.py" 18080 "$OUT" & pids+=($!)
start_injector() {
  "$OUT/rum-injector" --grpc-bind-address :19001 --metrics-bind-address :18081 --health-probe-bind-address :18082 \
    --collector-url http://127.0.0.1:18080/collect --assets-dir "$ROOT/web/dist" --hosts localhost \
    --log-level debug 2>>"$OUT/injector.log" & INJ=$!; pids+=($INJ)
}
start_injector
docker run -d --name rum-e2e-envoy -p 10000:10000 -p 19901:9901 -v "$OUT/envoy.yaml:/etc/envoy/envoy.yaml:ro" \
  --add-host host.docker.internal:host-gateway "$ENVOY_IMAGE" >/dev/null
# Ready = the injector answers through Envoy (fail-open would mask it on other paths).
ready=0
for _ in $(seq 150); do curl -fs -o /dev/null http://localhost:10000/__rum/m.js && { ready=1; break; }; sleep 0.2; done
[[ $ready == 1 ]] || { echo "Envoy never reached the injector"; docker logs rum-e2e-envoy 2>&1 | tail -20; exit 1; }
# ext_proc counters relative to now: the readiness loop may have failed open.
curl -s localhost:19901/stats >"$OUT/stats0"
stat1() { awk -v k="ext_proc.$1: " 'index($0,k){print $2; f=1; exit} END{if(!f) print 0}' "$2"; }
stat() { curl -s localhost:19901/stats >"$OUT/stats1"; echo $(( $(stat1 "$1" "$OUT/stats1") - $(stat1 "$1" "$OUT/stats0") )); }
ended0() { curl -s localhost:18081/metrics | awk -v k="rum_injector_streams_ended_total{how=\"$1\"} " 'index($0,k)==1{print $2; f=1} END{if(!f) print 0}'; }
HC0=$(ended0 half_close); CN0=$(ended0 canceled)

fail=0
check() { if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; fail=1; fi; }
H='-H Accept:text/html -H x-rum-edge:tunnel'
get() { curl -s $H "$@"; }

B=$(get http://localhost:10000/)
INL='<head><script>window.__rumCfg={env:"prod",faro:1,sr:100};'
check "inline injection after <head>" '[[ $B == *"$INL"* && $B == *"</script><title>t</title>"* ]]'
check "upstream sees no accept-encoding / edge header on HTML" 'grep -q "^/ ae='"''"' edge=None" '"$OUT"'/upstream.log'

B=$(get http://localhost:10000/csp)
check "nonce copied from CSP" '[[ $B == *"<head><script nonce=\"R4nd0m\">window.__rumCfg"* ]]'
B=$(get http://localhost:10000/strict)
check "external fallback under strict CSP" '[[ $B == *"<head><script src=\"/__rum/m.js\" data-env=\"prod\" data-faro=\"1\" data-sr=\"100\" async></script><title>"* ]]'
B=$(curl -s -D- $H http://localhost:10000/optout)
check "X-RUM: off respected and stripped" '[[ $B != *"__rum"* && $B != *"x-rum:"* ]]'

B=$(curl -s --compressed -D "$OUT/gz.h" $H -H 'Accept-Encoding: gzip' http://localhost:10000/gz)
check "gzip-capable upstream page injected, Envoy recompresses" '[[ $B == *"__rumCfg"* ]] && grep -qi "content-encoding: gzip" "$OUT/gz.h"'

B=$(get http://localhost:10000/big)
check "600 KB chunked page, <head> split across chunks" '[[ ${#B} -gt 600000 && $B == *"$INL"* && $B == *"</body></html>" ]]'

B=$(curl -s -D- -H 'Accept: */*' -H 'Accept-Encoding: gzip' http://localhost:10000/app.js)
check "static keeps upstream bytes, no injection" '[[ $B != *"__rum"* ]]'

B=$(curl -s -o /dev/null -w '%{http_code} %{size_download}' http://localhost:10000/__rum/m.js)
check "/__rum/m.js served by injector ($B)" '[[ $B == 200* ]]'
B=$(curl -s -o /dev/null -w '%{http_code}' http://localhost:10000/__rum/sdk/faro-web-sdk-2.16.0.iife.js)
check "/__rum/sdk served" '[[ $B == 200 ]]'
B=$(curl -s -o /dev/null -w '%{http_code}' http://localhost:10000/__rum/nope)
check "/__rum/unknown is 404" '[[ $B == 404 ]]'

C=$(curl -s -o /dev/null -w '%{http_code}' -H x-rum-edge:tunnel -H 'Content-Type: application/json' \
  --data '{"meta":{"page":{"url":"http://localhost/x"},"user":{"attributes":{"country":"DE","edge":"cdn"}}},"traces":{"resourceSpans":[{"scopeSpans":[{"spans":[{"name":"documentLoad","attributes":[{"key":"rum.edge","value":{"stringValue":"forged"}}]}]}]}]}}' http://localhost:10000/__rum/collect)
sleep 0.5
check "collect 202 and forwarded with edge stamped" '[[ $C == 202 ]] && grep -q "\"edge\":\"tunnel\"" "$OUT/collector.log" && ! grep -q country "$OUT/collector.log"'
check "trace resource carries rum.edge=tunnel, forged span attr dropped" 'grep -q "\"key\":\"rum.edge\",\"value\":{\"stringValue\":\"tunnel\"}" "$OUT/collector.log" && ! grep -q forged "$OUT/collector.log"'
C=$(curl -s -o /dev/null -w '%{http_code}' --data '{"meta":{"page":{"url":"https://evil.example/"}}}' http://localhost:10000/__rum/collect)
check "forged page_url rejected (403)" '[[ $C == 403 ]]'

rh() { curl -s localhost:18081/metrics | awk '/^rum_injector_message_duration_seconds_count\{phase="response_headers"\}/{print $2}'; }
before=$(rh); for _ in 1 2 3 4 5; do curl -s -o /dev/null -H 'Accept: */*' http://localhost:10000/app.js; done; after=$(rh)
check "static: response headers not sent to injector ($before -> $after)" '[[ $before == "$after" ]]'

# Envoy's view of the streams since ready (before the hang/down checks, which fail open on purpose).
sleep 0.3
started=$(stat streams_started); closed=$(stat streams_closed)
bad=$(( $(stat streams_failed) + $(stat failure_mode_allowed) + $(stat message_timeouts) + $(stat spurious_msgs_received) ))
hc=$(( $(ended0 half_close) - HC0 )); cn=$(( $(ended0 canceled) - CN0 ))
echo "     envoy ext_proc: started=$started closed=$closed failed+fail_open+timeouts+spurious=$bad; injector ended: half_close=$hc canceled=$cn"
check "ext_proc: no failures, timeouts, fail-open or spurious messages" '[[ $bad == 0 && $started -gt 0 ]]'
if [[ $GRACEFUL == 1 ]]; then
  check "graceful: every stream half-closed by Envoy, none reset" '[[ $hc == "$started" && $cn == 0 ]]'
else
  check "default: Envoy resets streams (CANCELLED)" '[[ $cn -gt 0 ]]'
fi

kill -STOP $INJ
T=$(get -o /dev/null -w '%{http_code} %{time_total}' http://localhost:10000/)
kill -CONT $INJ
check "injector hung: page served after ~messageTimeout [$T]" '[[ $T == 200* ]] && awk "BEGIN{exit !(${T#* } < 1.0)}"'

kill $INJ; sleep 0.5
B=$(get -o /dev/null -w '%{http_code}' http://localhost:10000/)
check "injector down: page still served (failOpen) [$B]" '[[ $B == 200 ]]'
B=$(get http://localhost:10000/)
check "injector down: no injection" '[[ $B != *"__rum"* ]]'

echo "--- metrics sample"; start_injector; for _ in $(seq 50); do curl -fs -o /dev/null http://localhost:10000/__rum/m.js && break; sleep 0.2; done; get -o /dev/null http://localhost:10000/
curl -s localhost:18081/metrics | grep -E '^rum_injector_(requests|responses|injections)_total' || true
[[ $fail == 0 ]] && echo PASS || { echo "logs in $OUT"; exit 1; }

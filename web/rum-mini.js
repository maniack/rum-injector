// rum-injector mini collector.
//
// Inlined by rum-injector (Envoy ext_proc) right after <head>, so it runs from
// the first bytes of the HTML, even when the rest of the page never arrives
// (for example on networks that stall long connections), and without an extra
// request. ~6.5 KB gzip. It reports in the Grafana Faro wire format to
// /__rum/collect, so Alloy's faro.receiver works unchanged:
//   events   faro.performance.navigation / faro.performance.resource (Faro's
//            attribute names), rum.page.incomplete (page left before load)
//   measurements web-vitals (lcp, fcp, ttfb, inp)
//   traces   one trace per page view: root span "documentLoad" (this script's
//            traceId/rootSpanId), children "documentFetch" + one span per
//            network-fetched resource
// After `load` it pulls in the full Faro SDK + tracing (errors, fetch/XHR spans)
// and gives Faro a context manager whose base context is the documentLoad span,
// so Faro's fetch spans, and proxy spans continuing their traceparent, land
// in the same trace.
import { onLCP, onFCP, onTTFB, onINP } from 'web-vitals';

(function () {
  if (window.__rum) return;
  var me = document.currentScript;
  var cfg = window.__rumCfg || {};
  // Per-host settings come from rum-injector: inline as window.__rumCfg, or
  // data-* on the external tag. edge is a placeholder only: the server
  // overwrites meta.user.attributes.edge from the gateway header on collect.
  var attr = function (n, d) {
    if (cfg[n] != null) return String(cfg[n]);
    var v = me && me.getAttribute('data-' + n);
    return v != null && v !== '' ? v : d;
  };
  var edge = attr('edge', 'unknown');
  var appName = 'rum';
  var appEnv = attr('env', 'prod');
  var faroOn = attr('faro', '1') !== '0';
  var sr = Math.max(0, Math.min(100, parseInt(attr('sr', '100'), 10) || 0));
  // Session sampling, decided once per tab session so a session is all or nothing.
  if (sr < 100) {
    var keep;
    try { keep = sessionStorage.getItem('rum.s'); } catch (e) {}
    if (keep !== '1' && keep !== '0') {
      keep = Math.random() * 100 < sr ? '1' : '0';
      try { sessionStorage.setItem('rum.s', keep); } catch (e) {}
    }
    if (keep === '0') { window.__rum = { sampled: false }; return; }
  }
  var nonce = (me && me.nonce) || '';
  var P = performance;
  var T0 = P.timeOrigin || Date.now() - P.now();
  var URL_ = '/__rum/collect';
  var FARO_V = '2.16.0';
  var BASE_WINDOW_MS = 60000; // Faro spans after this are their own traces

  var hex = function (n) {
    var a = new Uint8Array(n), s = '';
    crypto.getRandomValues(a);
    for (var i = 0; i < n; i++) s += (a[i] < 16 ? '0' : '') + a[i].toString(16);
    return s;
  };
  var sid;
  try {
    sid = sessionStorage.getItem('rum.sid');
    if (!sid) { sid = hex(8); sessionStorage.setItem('rum.sid', sid); }
  } catch (e) { sid = hex(8); }
  var traceId = hex(16), rootId = hex(8), docId = hex(8);
  window.__rum = { traceId: traceId, spanId: rootId, sid: sid };

  // ---- wire format --------------------------------------------------------
  var meta = {
    sdk: { name: 'rum-injector-mini', version: '1' },
    app: { name: appName, environment: appEnv },
    user: { attributes: { edge: edge } },
    session: { id: sid },
    page: { url: location.href },
    browser: { userAgent: navigator.userAgent }
  };
  var iso = function (ms) { return new Date(T0 + ms).toISOString(); };
  // unix nanos as a string; ms floats above 2^53 ns would lose precision
  var ns = function (ms) {
    var t = T0 + ms, w = Math.floor(t), f = Math.round((t - w) * 1e6);
    if (f >= 1e6) { w += 1; f -= 1e6; }
    return String(w) + ('00000' + f).slice(-6);
  };
  var S = function (v) { return v == null || v !== v ? '' : String(Math.round(v > 0 ? v : 0)); };
  var kv = function (o) {
    var r = [];
    for (var k in o) if (o[k] !== '' && o[k] != null) r.push({ key: k, value: { stringValue: String(o[k]) } });
    return r;
  };

  var q = { events: [], measurements: [], spans: [] };
  var send = function () {
    if (!q.events.length && !q.measurements.length && !q.spans.length) return;
    var body = { meta: meta, events: q.events, measurements: q.measurements, logs: [], exceptions: [] };
    if (q.spans.length) {
      body.traces = { resourceSpans: [{
        resource: { attributes: kv({ 'service.name': appName, 'deployment.environment': appEnv }) },
        scopeSpans: [{ scope: { name: 'rum-injector-mini', version: '1' }, spans: q.spans }]
      }] };
    }
    q = { events: [], measurements: [], spans: [] };
    var s = JSON.stringify(body);
    // sendBeacon survives pagehide; 64 KB cap, so split big batches
    if (s.length > 60000 && (body.events.length > 1 || (body.traces && body.traces.resourceSpans[0].scopeSpans[0].spans.length > 1))) {
      var ev = body.events, sp = body.traces ? body.traces.resourceSpans[0].scopeSpans[0].spans : [];
      q = { events: ev.slice(0, ev.length >> 1), measurements: body.measurements, spans: sp.slice(0, sp.length >> 1) };
      send();
      q = { events: ev.slice(ev.length >> 1), measurements: [], spans: sp.slice(sp.length >> 1) };
      send();
      return;
    }
    var blob = new Blob([s], { type: 'application/json' });
    if (!(navigator.sendBeacon && navigator.sendBeacon(URL_, blob))) {
      try { fetch(URL_, { method: 'POST', body: s, keepalive: true, headers: { 'Content-Type': 'application/json' } }).catch(function () {}); } catch (e) {}
    }
  };
  var timer = 0;
  var later = function () { if (!timer) timer = setTimeout(function () { timer = 0; send(); }, 3000); };
  var event = function (name, attrs, atMs) {
    q.events.push({ name: name, domain: 'browser', attributes: attrs, timestamp: iso(atMs) });
    later();
  };
  var span = function (id, parent, name, startMs, endMs, attrs, err) {
    var s = { traceId: traceId, spanId: id, name: name, kind: 3,
      startTimeUnixNano: ns(startMs), endTimeUnixNano: ns(Math.max(endMs, startMs)), attributes: kv(attrs) };
    if (parent) s.parentSpanId = parent;
    if (err) s.status = { code: 2, message: err };
    q.spans.push(s);
  };

  // ---- resource timing (same fields as Faro's PerformanceInstrumentation) ---
  var host = function (u) { try { return new URL(u).host; } catch (e) { return ''; } };
  var timing = function (e) {
    var ts = e.transferSize, dec = e.decodedBodySize, enc = e.encodedBodySize, st = e.responseStatus;
    var cache = 'fullLoad';
    if (ts === 0) { if (dec > 0) cache = 'cache'; }
    else if (ts === undefined) { if (!e.duration) cache = 'cache'; } // Safari: no transferSize
    else if (st == null ? enc > 0 && ts < enc : st === 304) cache = 'conditionalFetch';
    return {
      name: e.name, httpHost: host(e.name), duration: S(e.duration),
      dnsLookupTime: S(e.domainLookupEnd - e.domainLookupStart),
      tcpHandshakeTime: S(e.connectEnd - e.connectStart),
      tlsNegotiationTime: S(e.secureConnectionStart > 0 ? e.connectEnd - e.secureConnectionStart : 0),
      requestTime: S(e.responseStart - e.requestStart), responseTime: S(e.responseEnd - e.responseStart),
      fetchTime: S(e.responseEnd - e.fetchStart), ttfb: S(e.responseStart - e.requestStart),
      responseStatus: S(st), decodedBodySize: S(dec), encodedBodySize: S(enc), transferSize: S(ts),
      cacheHitStatus: cache, protocol: e.nextHopProtocol || '', initiatorType: e.initiatorType,
      renderBlockingStatus: e.renderBlockingStatus || '', faroNavigationId: docId
    };
  };
  var seen = {};
  var onResource = function (e) {
    if (e.name.indexOf(URL_) >= 0) return;
    seen[e.name] = 1;
    var a = timing(e);
    a.faroResourceId = hex(8);
    event('faro.performance.resource', a, e.startTime);
    // fetch/XHR get a real span from Faro once it is up (with the Envoy side
    // under it), so no second, timing-only span for those.
    var faroOwns = window.GrafanaFaroWebTracing && (e.initiatorType === 'fetch' || e.initiatorType === 'xmlhttprequest');
    if (!faroOwns && (a.cacheHitStatus === 'fullLoad' || a.cacheHitStatus === 'conditionalFetch')) {
      span(hex(8), rootId, 'resourceFetch ' + e.initiatorType, e.startTime, e.responseEnd || e.startTime + e.duration, {
        'url.full': e.name, 'http.response.status_code': S(e.responseStatus), 'network.protocol.name': e.nextHopProtocol,
        'http.response.body.size': S(e.encodedBodySize), 'rum.ttfb_ms': a.ttfb, 'rum.cache': a.cacheHitStatus
      });
    }
  };
  try {
    new PerformanceObserver(function (l) { l.getEntries().forEach(onResource); })
      .observe({ type: 'resource', buffered: true });
  } catch (e) {}

  // ---- document + root span -----------------------------------------------
  var done = false;
  // Navigating away aborts in-flight subresources and that abort itself fires
  // `load`, so a page the user gave up on would look complete. beforeunload
  // runs before the abort; removed in finish() (Firefox skips bfcache for
  // pages that keep a beforeunload listener).
  var leaving = false;
  var onLeave = function () { leaving = true; };
  addEventListener('beforeunload', onLeave);
  var finish = function (complete) {
    if (done) return;
    done = true;
    removeEventListener('beforeunload', onLeave);
    complete = complete && !leaving;
    var n = P.getEntriesByType('navigation')[0] || {};
    var now = P.now();
    var end = complete ? (n.loadEventEnd || n.duration || now) : now;
    var navAttrs = timing(n);
    if (complete) {
      navAttrs.pageLoadTime = S(n.domComplete - n.fetchStart);
      navAttrs.domProcessingTime = S(n.domComplete - n.domInteractive);
      navAttrs.domContentLoadHandlerTime = S(n.domContentLoadedEventEnd - n.domContentLoadedEventStart);
      navAttrs.onLoadTime = S(n.loadEventEnd - n.loadEventStart);
      navAttrs.ttfb = S(Math.max(n.responseStart - (n.activationStart || 0), 0));
      navAttrs.type = n.type || '';
      event('faro.performance.navigation', navAttrs, n.startTime || 0);
    } else {
      // Left (or hid the tab) before `load`: the case a freezing link produces.
      // Resources with no Resource Timing entry yet are still in flight.
      var pending = [];
      var els = document.querySelectorAll('script[src],link[rel~="stylesheet"][href],link[rel="preload"][href],img[src]');
      for (var i = 0; i < els.length && pending.length < 30; i++) {
        var u = els[i].src || els[i].href;
        if (u && !seen[u] && u.indexOf('/__rum/') < 0) pending.push(u);
      }
      event('rum.page.incomplete', {
        elapsed: S(now), ttfb: S(n.responseStart), documentResponseEnd: S(n.responseEnd),
        domInteractive: S(n.domInteractive), readyState: document.readyState,
        pendingCount: String(pending.length), pending: pending.join(' '),
        protocol: n.nextHopProtocol || '', faroNavigationId: docId
      }, now);
    }
    span(docId, rootId, 'documentFetch', n.fetchStart || 0, n.responseEnd || now, {
      'url.full': location.href, 'rum.ttfb_ms': S(n.responseStart - n.requestStart),
      'http.response.body.size': S(n.encodedBodySize), 'network.protocol.name': n.nextHopProtocol || ''
    }, n.responseEnd ? '' : 'document still downloading');
    span(rootId, '', 'documentLoad', 0, end, {
      'url.full': location.href, 'rum.edge': edge, 'session.id': sid,
      'rum.complete': complete ? 'true' : 'false', 'document.ready_state': document.readyState
    }, complete ? '' : 'page left before load');
    send();
  };
  addEventListener('load', function () { setTimeout(function () { finish(true); if (!leaving && faroOn) loadFaro(); }, 0); });
  var bye = function () { finish(document.readyState === 'complete'); send(); };
  addEventListener('pagehide', bye);
  document.addEventListener('visibilitychange', function () { if (document.visibilityState === 'hidden') bye(); });

  // ---- web vitals ----------------------------------------------------------
  var vital = function (m) {
    var v = {}; v[m.name.toLowerCase()] = m.value;
    q.measurements.push({ type: 'web-vitals', values: v, timestamp: new Date().toISOString(),
      context: { rating: m.rating || '', navigation_type: m.navigationType || '' },
      trace: { trace_id: traceId, span_id: rootId } });
    later();
  };
  onLCP(vital); onFCP(vital); onTTFB(vital); onINP(vital);

  // ---- full Faro (errors + fetch/XHR spans), glued into this trace --------
  // Minimal OTel Context: OTel looks the active span up by
  // Symbol.for('OpenTelemetry Context Key SPAN') and only calls spanContext().
  function Ctx(m) { this._m = m || new Map(); }
  Ctx.prototype.getValue = function (k) { return this._m.get(k); };
  Ctx.prototype.setValue = function (k, v) { var m = new Map(this._m); m.set(k, v); return new Ctx(m); };
  Ctx.prototype.deleteValue = function (k) { var m = new Map(this._m); m['delete'](k); return new Ctx(m); };
  var ROOT = new Ctx();
  var parentSpan = {
    spanContext: function () { return { traceId: traceId, spanId: rootId, traceFlags: 1, isRemote: true }; },
    isRecording: function () { return false; },
    setAttribute: function () { return this; }, setAttributes: function () { return this; },
    addEvent: function () { return this; }, setStatus: function () { return this; },
    updateName: function () { return this; }, end: function () {}, recordException: function () {}
  };
  var BASE = ROOT.setValue(Symbol.for('OpenTelemetry Context Key SPAN'), parentSpan);
  var cm = {
    _c: null,
    active: function () { return this._c || (P.now() < BASE_WINDOW_MS ? BASE : ROOT); },
    'with': function (ctx, fn, self) {
      var prev = this._c, args = Array.prototype.slice.call(arguments, 3);
      this._c = ctx || ROOT;
      try { return fn.apply(self, args); } finally { this._c = prev; }
    },
    bind: function (ctx, target) {
      if (typeof target !== 'function') return target;
      var m = this;
      return function () { var a = arguments, t = this; return m['with'](ctx, function () { return target.apply(t, a); }); };
    },
    enable: function () { return this; },
    disable: function () { this._c = null; return this; }
  };
  var load = function (src, cb) {
    var s = document.createElement('script');
    s.src = src; s.async = true; if (nonce) s.nonce = nonce; s.onload = cb;
    document.head.appendChild(s);
  };
  function loadFaro() {
    load('/__rum/sdk/faro-web-sdk-' + FARO_V + '.iife.js', function () {
      load('/__rum/sdk/faro-web-tracing-' + FARO_V + '.iife.js', function () {
        var F = window.GrafanaFaroWebSdk, Tr = window.GrafanaFaroWebTracing;
        if (!F || !F.initializeFaro) return;
        // Performance and web-vitals come from this script; Faro would duplicate them.
        var inst = F.getWebInstrumentations({
          captureConsole: false, enablePerformanceInstrumentation: false,
          enableContentSecurityPolicyInstrumentation: false
        }).filter(function (i) { return i.name.indexOf('web-vitals') < 0; });
        if (Tr && Tr.TracingInstrumentation) inst.push(new Tr.TracingInstrumentation({ contextManager: cm }));
        F.initializeFaro({
          url: URL_,
          app: { name: appName, environment: appEnv },
          user: { attributes: { edge: edge } },
          sessionTracking: { session: { id: sid } },
          instrumentations: inst
        });
      });
    });
  }
})();

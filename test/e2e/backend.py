"""Test upstream + fake collector for the e2e check (python3 -I backend.py PORT OUTDIR)."""
import gzip, http.server, os, sys

PORT, OUT = int(sys.argv[1]), sys.argv[2]
PAGE = b"<!doctype html><html><head><title>t</title></head><body>hello</body></html>"

class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def send(self, code, body, ctype="text/html; charset=utf-8", extra=()):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        for k, v in extra:
            self.send_header(k, v)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        ae = self.headers.get("Accept-Encoding", "")
        with open(os.path.join(OUT, "upstream.log"), "a") as f:
            f.write(f"{self.path} ae={ae!r} edge={self.headers.get('x-rum-edge')!r}\n")
        p = self.path
        if p == "/":
            self.send(200, PAGE)
        elif p == "/csp":
            self.send(200, PAGE, extra=[("Content-Security-Policy", "script-src 'nonce-R4nd0m' 'strict-dynamic'")])
        elif p == "/strict":
            self.send(200, PAGE, extra=[("Content-Security-Policy", "script-src 'self'")])
        elif p == "/optout":
            self.send(200, PAGE, extra=[("X-RUM", "off")])
        elif p == "/gz":
            if "gzip" in ae:
                self.send(200, gzip.compress(PAGE), extra=[("Content-Encoding", "gzip")])
            else:
                self.send(200, PAGE)
        elif p == "/big":
            # chunked, head split across writes, ~600 KB
            self.send_response(200)
            self.send_header("Content-Type", "text/html")
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            parts = [b"<!doctype html><html><he", b"ad><title>big</title></head><body>"] + [b"x" * 60000] * 10 + [b"</body></html>"]
            for c in parts:
                self.wfile.write(b"%x\r\n%s\r\n" % (len(c), c))
                self.wfile.flush()
            self.wfile.write(b"0\r\n\r\n")
        elif p == "/app.js":
            self.send(200, b"console.log(1);" * 100, ctype="application/javascript")
        else:
            self.send(404, b"nf", ctype="text/plain")

    def do_POST(self):
        n = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(n)
        with open(os.path.join(OUT, "collector.log"), "ab") as f:
            f.write(self.path.encode() + b" " + body + b"\n")
        self.send(204, b"", ctype="text/plain")

    def log_message(self, *a):
        pass

http.server.ThreadingHTTPServer(("0.0.0.0", PORT), H).serve_forever()

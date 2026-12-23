"""Behaviour shared by the fake examples that the harness regression tests run in place of the real ones.

Each fake reads its mode from FAKE_<NAME> (default "ok"). It needs what the real example needs: a fresh HOME holding
the API endpoint, the endpoint and admin token in its environment, and an importable SDK.

A public fake reports its share the way zrok v2 does, as a bare host name '<token>.public.localhost', and serves as
that share's frontend: a plain HTTP server on loopback at the harness's frontend port (ZROK2_FRONTEND_PORT), which
answers only requests whose Host is the share's name. curl resolves any '.localhost' name to loopback itself, so the
request reaches it by name. Every request it receives is appended to FAKE_FRONTEND_LOG when that is set.
"""

import http.server
import json
import os
import signal
import sys
import threading
import time


def mode(name):
    return os.environ.get("FAKE_" + name.upper().replace("-", "_"), "ok")


def require_environment():
    """Fail the way common.get_root() fails without an endpoint, admin token or configured HOME."""
    token = os.environ.get("ZROK2_ADMIN_TOKEN", "")
    endpoint = os.environ.get("ZROK2_API_ENDPOINT", "")
    try:
        with open(os.path.join(os.environ["HOME"], ".zrok2", "config.json")) as f:
            configured = json.load(f).get("apiEndpoint", "")
    except (OSError, ValueError, KeyError):
        configured = ""
    if not token or not endpoint or configured != endpoint:
        print("environment is not enabled; set ZROK2_ENABLE_TOKEN or both ZROK2_API_ENDPOINT and ZROK2_ADMIN_TOKEN",
              file=sys.stderr)
        sys.exit(1)


def before_ready(m):
    """Apply the modes that act before the example reports its share."""
    if m == "crash":
        print("unable to create share: simulated failure", file=sys.stderr)
        sys.exit(3)
    if m == "leak-token":
        token = os.environ.get("ZROK2_ADMIN_TOKEN", "")
        print(f"failed to create account with admin token {token}", file=sys.stderr)
        print(f"admin token {token}")
        sys.exit(3)
    if m == "hang":
        while True:
            time.sleep(1)
    if m == "ignore-sigint":
        signal.signal(signal.SIGINT, signal.SIG_IGN)
    if m == "lock-home":
        locked = os.path.join(os.environ["HOME"], "locked")
        os.makedirs(locked)
        with open(os.path.join(locked, "file"), "w") as f:
            f.write("x")
        os.chmod(locked, 0o500)


def frontend(name, body, m):
    """Serve a public share's frontend on loopback at the frontend port, answering GET requests for the share's host
    with body(path); returns the server and the share's host name."""
    host = name.replace("-", "") + "tok.public.localhost"
    served = "other" + host if m == "wrong-host" else host
    record = os.environ.get("FAKE_FRONTEND_LOG", "")

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            requested = self.headers.get("Host", "")
            if record:
                with open(record, "a") as f:
                    f.write(f"{name} host={requested} path={self.path}\n")
            if requested.rsplit(":", 1)[0].lower() != served:
                data, code = b"no such share", 404
            else:
                try:
                    data, code = body(self.path), 200
                except Exception as e:  # noqa: BLE001
                    data, code = f"bad gateway: {e}".encode(), 502
            self.send_response(code)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def log_message(self, *args):
            pass

    srv = http.server.ThreadingHTTPServer(("127.0.0.1", int(os.environ["ZROK2_FRONTEND_PORT"])), Handler)
    srv.daemon_threads = True
    if m == "unreachable":
        srv.server_close()
    return srv, host


def endpoints(host, m, target=""):
    """The endpoint list a public example reports, as zrok v2 returns it, or a defective one for the mode."""
    if m == "no-endpoint":
        return []
    if m == "empty-endpoint":
        return ["", host]
    if m == "hostile-endpoint":
        return [os.environ.get("ZROK2_ADMIN_TOKEN", "") + "\x1b[2J::warning::injected." + host]
    if m == "url-endpoint":
        return [f"http://{host}:{os.environ['ZROK2_FRONTEND_PORT']}"]
    if m == "address-endpoint":
        return ["127.0.0.1"]
    if m == "target-endpoint":
        return [target]
    if m == "several-endpoints":
        return [host, "second" + host]
    return [host]


def run(srv, m):
    """Serve until SIGINT, as the real examples do; exit-early stops right after reporting the endpoint."""
    if m == "exit-early":
        sys.exit(4)
    if m != "unreachable":
        threading.Thread(target=srv.serve_forever, daemon=True).start()
    while True:
        time.sleep(0.2)

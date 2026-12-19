"""Behaviour shared by the fake examples that the harness regression tests run in place of the real ones.

Each fake reads its mode from FAKE_<NAME> (default "ok"). It needs what the real example needs: a fresh HOME holding
the API endpoint, the endpoint and admin token in its environment, and an importable SDK. The frontends are plain
HTTP servers on loopback.
"""

import http.server
import json
import os
import signal
import socket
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


def closed_url():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return f"http://127.0.0.1:{port}"


def frontend(body):
    """Serve GET requests on loopback with body(path); returns the server and its url."""

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            try:
                data = body(self.path)
                code = 200
            except Exception as e:  # noqa: BLE001
                data = f"bad gateway: {e}".encode()
                code = 502
            self.send_response(code)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def log_message(self, *args):
            pass

    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    srv.daemon_threads = True
    return srv, f"http://127.0.0.1:{srv.server_address[1]}"


def endpoint(url, m):
    if m == "no-endpoint":
        return ""
    if m == "unreachable":
        return closed_url()
    return url


def run(srv, m):
    """Serve until SIGINT, as the real examples do; exit-early stops right after reporting the endpoint."""
    if m == "exit-early":
        sys.exit(4)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    while True:
        time.sleep(0.2)

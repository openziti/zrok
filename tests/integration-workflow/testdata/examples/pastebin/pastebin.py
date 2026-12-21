#!/usr/bin/env python3
"""Fake pastebin example. copyto serves stdin on loopback until SIGINT and one more connection, as the real one
does; pastefrom, run with the same HOME, finds it through a file named for the share token."""

import os
import secrets
import signal
import socket
import sys
import time

sys.path.insert(0, os.path.join(os.path.dirname(__file__), '..'))
import fakeexample as fx  # noqa: E402

import openziti  # noqa: E402,F401
import zrok2.listener  # noqa: E402,F401
import zrok2.dialer  # noqa: E402,F401


def rendezvous(token):
    d = os.path.join(os.environ["HOME"], ".fake-pastebin")
    os.makedirs(d, exist_ok=True)
    return os.path.join(d, token)


def copyto():
    m = fx.mode("copyto")
    fx.require_environment()
    fx.before_ready(m)
    if os.isatty(sys.stdin.fileno()):
        raise Exception("'copyto' requires input from stdin")
    data = sys.stdin.buffer.read()
    if m == "wrong-content":
        data = data.upper()
    if m == "truncate":
        data = data[:len(data) // 2]

    stop = {"requested": False}

    def on_sigint(signum, frame):
        print("\nCtrl-C detected. Next connection will close server")
        if m != "ignore-stop":
            stop["requested"] = True

    signal.signal(signal.SIGINT, on_sigint)
    server = socket.socket()
    server.bind(("127.0.0.1", 0))
    server.listen()
    token = "fake" + secrets.token_hex(6)
    with open(rendezvous(token), "w") as f:
        f.write(str(server.getsockname()[1]))
    print("access your pastebin using 'pastebin.py pastefrom " + token + "'")
    if m == "exit-after-ready":
        server.close()
        print("simulated listener failure", file=sys.stderr)
        sys.exit(1)
    while not stop["requested"]:
        conn, _ = server.accept()
        with conn:
            conn.sendall(data)
    print("Server stopped.")


def pastefrom(token):
    m = fx.mode("pastefrom")
    fx.require_environment()
    if m == "fail":
        print("unable to create access: simulated failure", file=sys.stderr)
        sys.exit(1)
    if m == "hang":
        while True:
            time.sleep(1)
    with open(rendezvous(token)) as f:
        port = int(f.read())
    with socket.create_connection(("127.0.0.1", port), timeout=5) as c:
        data = c.recv(1024)
    print(data.decode('utf-8'))


if __name__ == "__main__":
    if sys.argv[1] == "copyto":
        copyto()
    else:
        pastefrom(sys.argv[2])

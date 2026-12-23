"""The decorator, Listener and Dialer through the real OpenZiti Python layer, with its native operations substituted.

openziti 1.5 and later return '(context, status)' from openziti.load, where earlier releases returned the context
alone. Each path must bind or dial with the context in both shapes, and must refuse an identity whose status says it
did not load. The Listener must wait in accept for a client, although binding leaves its socket non-blocking. The
substitutes stand in for the native library at the boundary the Python layer calls (openziti.zitilib), so the layer's
own context, socket and monkeypatch code runs as installed."""

import errno
import os
import socket

import pytest

openziti = pytest.importorskip("openziti")


def _layer_version():
    try:
        return tuple(int(part) for part in openziti.__version__.split(".")[:2])
    except ValueError:
        return 0, 0


if _layer_version() < (1, 5):
    pytest.skip(f"the native substitutes model openziti 1.5 and later, not '{openziti.__version__}'",
                allow_module_level=True)

import zrok2.decor  # noqa: E402
import zrok2.dialer  # noqa: E402
import zrok2.listener  # noqa: E402

HANDLE = 7
FAILED = -14
TOKEN = "shrtoken1234"
PORT = 18765

# the socket class before any openziti monkeypatch replaces it
PySocket = socket.socket


class FakeRoot:
    """The two methods the identity loading reads from an environment root."""

    def __init__(self, path):
        self.path = path

    def EnvironmentIdentityName(self):
        return "environment"

    def ZitiIdentityNamed(self, name):
        assert name == "environment"
        return self.path


class Native:
    """Stands in for openziti.zitilib's native operations and records what the Python layer asks of them."""

    def __init__(self):
        self.status = 0
        self.loaded = []
        self.bound = []
        self.listening = []
        self.accepted = []
        self.dialed = []
        self.address_dials = []

    def load(self, path, timeout=0):
        self.loaded.append(path)
        return HANDLE, self.status

    def ziti_socket(self, type):
        # a real descriptor, owned from here on by the ZitiSocket the layer wraps around it
        return PySocket(socket.AF_INET, socket.SOCK_STREAM).detach()

    def bind(self, fd, ztx, service, terminator=None):
        self.bound.append((ztx, service))
        # the c sdk (1.18.3, which openziti 1.7.1 bundles) bridges a bound socket with its descriptor left non-blocking
        # on posix
        os.set_blocking(fd, False)

    def listen(self, fd, backlog):
        self.listening.append(fd)

    def accept(self, fd):
        # called before any client arrives: the native accept fails at once on a non-blocking socket, which the layer
        # raises as BlockingIOError, and on a blocking one waits until the client arrives
        if not os.get_blocking(fd):
            raise BlockingIOError()
        self.accepted.append(fd)
        return PySocket(socket.AF_INET, socket.SOCK_STREAM).detach(), ("client", 0)

    def connect(self, fd, ztx, service, terminator=None):
        self.dialed.append((ztx, service))

    def connect_addr(self, fd, addr):
        # the native library dials an address only to a service with an intercept configuration; a share's service
        # has none, so it refuses
        self.address_dials.append(addr)
        raise OSError(errno.ECONNREFUSED, "no service for target address")


@pytest.fixture
def native(monkeypatch):
    n = Native()
    zl = openziti.zitilib
    monkeypatch.setattr(zl, "init", lambda: None)
    monkeypatch.setattr(zl, "load", n.load)
    monkeypatch.setattr(zl, "errorstr", lambda code: f"simulated error {code}")
    monkeypatch.setattr(zl, "ziti_socket", n.ziti_socket)
    monkeypatch.setattr(zl, "ziti_close", lambda fd: None)
    monkeypatch.setattr(zl, "bind", n.bind)
    monkeypatch.setattr(zl, "listen", n.listen)
    monkeypatch.setattr(zl, "accept", n.accept)
    monkeypatch.setattr(zl, "connect", n.connect)
    monkeypatch.setattr(zl, "connect_addr", n.connect_addr)
    # openziti's monkeypatch does not restore socket.socket on exit
    monkeypatch.setattr(socket, "socket", PySocket)
    return n


@pytest.fixture
def root(tmp_path):
    identity = tmp_path / "environment.json"
    identity.write_text("{}")
    return FakeRoot(str(identity))


@pytest.fixture(params=["context and status", "context alone"])
def shape(request, monkeypatch, native):
    """openziti.load as 1.5 and later return it, and as earlier releases did."""
    if request.param == "context alone":
        layer_load = openziti.load
        monkeypatch.setattr(openziti, "load", lambda path: layer_load(path)[0])
    return request.param


def serve_through_decorator(root):
    opts = {"cfg": zrok2.decor.Opts(root=root, shrToken=TOKEN, bindPort=PORT)}

    @zrok2.decor.zrok(opts=opts)
    def serve():
        # as waitress does in ProxyShare.run and the http-server example
        server = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        try:
            server.bind(("0.0.0.0", PORT))
        finally:
            PySocket.close(server)

    serve()


class TestLoadedIdentity:
    def test_the_decorator_binds_the_share(self, root, native, shape):
        serve_through_decorator(root)

        assert native.loaded == [root.path]
        assert native.bound == [(HANDLE, TOKEN)]

    def test_the_listener_binds_and_listens(self, root, native, shape):
        with zrok2.listener.Listener(TOKEN, root) as server:
            PySocket.close(server)

        assert native.loaded == [root.path]
        assert native.bound == [(HANDLE, TOKEN)]
        assert len(native.listening) == 1

    def test_the_listener_waits_for_a_client(self, root, native):
        with zrok2.listener.Listener(TOKEN, root) as server:
            try:
                conn, peer = server.accept()
                conn.close()
            finally:
                PySocket.close(server)

        assert peer == ("client", 0)
        assert len(native.accepted) == 1

    def test_the_dialer_dials_the_share_by_name(self, root, native, shape):
        client = zrok2.dialer.Dialer(TOKEN, root)
        PySocket.close(client)

        assert isinstance(client, PySocket)
        assert native.loaded == [root.path]
        assert native.dialed == [(HANDLE, TOKEN)]
        assert native.address_dials == []


class TestUnloadedIdentity:
    """A non-zero status refuses before anything is bound, dialed or patched."""

    def test_the_decorator_refuses(self, root, native):
        native.status = FAILED

        with pytest.raises(Exception, match=f"unable to load the ziti identity '{root.path}': 'simulated error "
                                            f"{FAILED}' \\(status {FAILED}\\)"):
            serve_through_decorator(root)

        assert native.bound == []
        assert socket.socket is PySocket

    def test_the_listener_refuses(self, root, native):
        native.status = FAILED

        with pytest.raises(Exception, match=f"unable to load the ziti identity '{root.path}'"):
            zrok2.listener.Listener(TOKEN, root)

        assert native.bound == []
        assert native.listening == []

    def test_the_dialer_refuses(self, root, native):
        native.status = FAILED

        with pytest.raises(Exception, match=f"unable to load the ziti identity '{root.path}'"):
            zrok2.dialer.Dialer(TOKEN, root)

        assert native.dialed == []
        assert native.address_dials == []

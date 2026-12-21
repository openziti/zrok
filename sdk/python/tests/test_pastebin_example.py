"""The pastebin example, run as the harness runs it: copyto and pastefrom in their own processes, with only the SDK's
controller and OpenZiti operations simulated.

copyto must announce its share only once it is listening, and both commands must exit with a failure's status,
although the example runs each command in a worker thread. pastefrom's stdout carries the pasted content and nothing
else. The simulated Listener and Dialer meet through a unix socket named for the share token, and every release the
example's exit handlers make is recorded."""

import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from pathlib import Path

import pytest

EXAMPLE = Path(__file__).resolve().parents[1] / "examples" / "pastebin" / "pastebin.py"
SRC = Path(__file__).resolve().parents[1] / "src"
TOKEN = "pastebintoken"
CONTENT = "zrok2 pastebin 0123456789abcdef\nsecond line\t0123456789abcdef"
TIMEOUT = 15

pytestmark = [
    pytest.mark.skipif(sys.platform == "win32", reason="the simulation uses unix sockets and SIGINT"),
    pytest.mark.skipif(not EXAMPLE.is_file(), reason="the examples are not part of this tree"),
]

# runs the example with the SDK's controller and OpenZiti operations simulated, by PASTEBIN_FAKE's mode
BOOT = r'''
import atexit, os, runpy, socket, sys, types

import zrok2
import zrok2.access
import zrok2.share

mode = os.environ.get("PASTEBIN_FAKE", "")
rendezvous = os.environ["PASTEBIN_RENDEZVOUS"]
command = sys.argv[2]


def event(what):
    with open(os.environ["PASTEBIN_EVENTS"], "a") as f:
        f.write(f"{command} {what}\n")


def get_root():
    atexit.register(event, "environment released")
    return object()


common = types.ModuleType("common")
common.get_root = get_root
sys.modules["common"] = common


class Share:
    Token = "pastebintoken"


def create_share(root, request):
    event("share created")
    return Share()


def create_access(root, request):
    if mode == "access-refused":
        raise Exception("(404) Reason: Not Found")
    event("access created")
    return object()


zrok2.share.CreateShare = create_share
zrok2.share.DeleteShare = lambda root, shr: event("share released")
zrok2.access.CreateAccess = create_access
zrok2.access.DeleteAccess = lambda root, acc: event("access released")


class Server(socket.socket):
    def accept(self):
        if mode == "accept-fails":
            raise BlockingIOError(11, "Resource temporarily unavailable")
        return super().accept()


class Listener:
    def __init__(self, token, root):
        if mode == "listener-fails":
            raise Exception("simulated listener failure")
        self.server = Server(socket.AF_UNIX, socket.SOCK_STREAM)
        self.server.bind(os.path.join(rendezvous, token))

    def __enter__(self):
        self.server.listen()
        return self.server

    def __exit__(self, *exc):
        self.server.close()


def Dialer(token, root):
    if mode == "nothing-sent":
        client, sender = socket.socketpair()
        sender.close()
        return client
    client = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    client.connect(os.path.join(rendezvous, token))
    return client


for name, attrs in (("listener", {"Listener": Listener}), ("dialer", {"Dialer": Dialer})):
    module = types.ModuleType("zrok2." + name)
    module.__dict__.update(attrs)
    sys.modules["zrok2." + name] = module
    setattr(zrok2, name, module)

sys.argv = sys.argv[1:]
runpy.run_path(sys.argv[0], run_name="__main__")
'''


class Run:
    """One example process: its stdout and stderr go to files, so a process that is never waited on cannot block."""

    def __init__(self, env, work, name, *args, stdin=None):
        self.out = work / f"{name}.out"
        self.err = work / f"{name}.err"
        with open(self.out, "w") as out, open(self.err, "w") as err:
            self.proc = subprocess.Popen([sys.executable, "-c", BOOT, str(EXAMPLE), *args], env=env, stdout=out,
                                         stderr=err, stdin=stdin if stdin is not None else subprocess.DEVNULL)

    def wait(self):
        return self.proc.wait(timeout=TIMEOUT)

    def stdout(self):
        return self.out.read_text()

    def stderr(self):
        return self.err.read_text()


class Pastebin:
    def __init__(self, work, rendezvous):
        self.work = work
        self.events_file = work / "events"
        path = os.pathsep.join(filter(None, [str(SRC), os.environ.get("PYTHONPATH")]))
        self.env = dict(os.environ, PASTEBIN_RENDEZVOUS=str(rendezvous), PASTEBIN_EVENTS=str(self.events_file),
                        PYTHONUNBUFFERED="1", PYTHONPATH=path)
        self.input = work / "input"
        self.input.write_text(CONTENT)
        self.copyto_run = None
        self.pastes = 0

    def copyto(self, mode=""):
        with open(self.input) as stdin:
            self.copyto_run = Run(dict(self.env, PASTEBIN_FAKE=mode), self.work, "copyto", "copyto", stdin=stdin)
        return self.copyto_run

    def wait_announced(self):
        deadline = time.monotonic() + TIMEOUT
        while time.monotonic() < deadline:
            if "pastebin.py pastefrom " + TOKEN in self.copyto_run.stdout():
                return
            if self.copyto_run.proc.poll() is not None:
                pytest.fail(f"copyto exited with status {self.copyto_run.proc.returncode} before it announced the "
                            f"share:\n{self.copyto_run.stderr()}")
            time.sleep(0.05)
        pytest.fail("copyto did not announce the share")

    def pastefrom(self, mode=""):
        self.pastes += 1
        run = Run(dict(self.env, PASTEBIN_FAKE=mode), self.work, f"pastefrom-{self.pastes}", "pastefrom", TOKEN)
        run.wait()
        return run

    def events(self, command):
        """What the command's processes did, in order; processes of one command run one after another."""
        lines = self.events_file.read_text().splitlines() if self.events_file.exists() else []
        return [line.split(" ", 1)[1] for line in lines if line.startswith(command + " ")]


@pytest.fixture
def pastebin(tmp_path):
    # a unix socket's path is limited to about a hundred characters, which pytest's temporary paths can exceed
    rendezvous = Path(tempfile.mkdtemp(prefix="pb-"))
    p = Pastebin(tmp_path, rendezvous)
    yield p
    if p.copyto_run is not None and p.copyto_run.proc.poll() is None:
        p.copyto_run.proc.kill()
        p.copyto_run.proc.wait()
    shutil.rmtree(rendezvous, ignore_errors=True)


def test_delivers_the_content_and_stops(pastebin):
    copyto = pastebin.copyto()
    pastebin.wait_announced()

    paste = pastebin.pastefrom()
    assert paste.proc.returncode == 0, paste.stderr()
    assert paste.stdout() == CONTENT + "\n"

    # on SIGINT copyto stops after its next connection, which still receives the content
    copyto.proc.send_signal(signal.SIGINT)
    last = pastebin.pastefrom()
    assert last.stdout() == CONTENT + "\n"
    assert copyto.wait() == 0, copyto.stderr()
    assert "Server stopped." in copyto.stdout()
    assert pastebin.events("copyto") == ["share created", "share released", "environment released"]
    assert pastebin.events("pastefrom") == ["access created", "access released", "environment released"] * 2


def test_copyto_that_cannot_listen_fails_without_announcing(pastebin):
    copyto = pastebin.copyto("listener-fails")

    assert copyto.wait() == 1
    assert "pastebin.py pastefrom" not in copyto.stdout()
    assert "simulated listener failure" in copyto.stderr()
    assert pastebin.events("copyto") == ["share created", "share released", "environment released"]


def test_copyto_that_cannot_accept_fails(pastebin):
    copyto = pastebin.copyto("accept-fails")

    assert copyto.wait() == 1
    assert "BlockingIOError" in copyto.stderr()
    assert pastebin.events("copyto") == ["share created", "share released", "environment released"]


def test_pastefrom_refused_access_fails_with_nothing_on_stdout(pastebin):
    pastebin.copyto()
    pastebin.wait_announced()

    paste = pastebin.pastefrom("access-refused")

    assert paste.proc.returncode == 1
    assert paste.stdout() == ""
    assert "unable to create access (404) Reason: Not Found" in paste.stderr()
    assert pastebin.events("pastefrom") == ["environment released"]


def test_pastefrom_that_receives_nothing_fails_with_nothing_on_stdout(pastebin):
    paste = pastebin.pastefrom("nothing-sent")

    assert paste.proc.returncode == 1
    assert paste.stdout() == ""
    assert "nothing was received from the share" in paste.stderr()
    assert pastebin.events("pastefrom") == ["access created", "access released", "environment released"]

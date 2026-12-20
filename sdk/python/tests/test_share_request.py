"""The share requests the SDK and the public examples actually send, through the real generated models, to a loopback
fixture that answers as the v2 controller does."""

import ast
import importlib
import json
import logging
import os
import pathlib
import runpy
import sys
import threading
import types
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

import zrok2.model as model
import zrok2.proxy as proxy
from zrok2.environment.root import Root, Metadata, Config, Environment, V
from zrok2.model import NameSelection
from zrok2.share import CreateShare
from zrok_api.api import ShareApi
from zrok_api.exceptions import ApiException

SDK = pathlib.Path(__file__).resolve().parent.parent
EXAMPLES = SDK / "examples"
TARGET = "http://127.0.0.1:9/"


class FixtureController:
    """Records each share request body and answers in the v2 controller's shape: 201 with application/zrok.v1+json, and
    for a public share one endpoint per name selection (the share token when the selection names nothing). The
    controller appends the namespace's name; the fixture has no namespaces, so it writes '<name>.<namespace
    token>.example'. Without an endpoint the controller's list is nil, which it serializes as null; set
    no_endpoints to [] to answer an empty array instead. Every request's method and path is recorded, and each
    unshare body; a GET is answered 404."""

    def __init__(self):
        self.shares = []
        self.unshares = []
        self.requests = []
        self.no_endpoints = None
        outer = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                outer.requests.append(("GET", self.path))
                self.send_response(404)
                self.send_header("Content-Length", "0")
                self.end_headers()

            def do_DELETE(self):
                outer.requests.append(("DELETE", self.path))
                body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
                if self.path.endswith("/unshare"):
                    outer.unshares.append(json.loads(body or b"{}"))
                self.send_response(200)
                self.send_header("Content-Type", "application/zrok.v1+json")
                self.send_header("Content-Length", "0")
                self.end_headers()

            def do_POST(self):
                outer.requests.append(("POST", self.path))
                body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
                doc = json.loads(body or b"{}")
                status, out = 200, b""
                if self.path.endswith("/share"):
                    outer.shares.append(doc)
                    endpoints = []
                    if doc.get("shareMode") == "public":
                        endpoints = [f"{s.get('name') or 'tok123'}.{s['namespaceToken']}.example"
                                     for s in doc.get("nameSelections") or []]
                    status = 201
                    out = json.dumps({"shareToken": "tok123",
                                      "frontendProxyEndpoints": endpoints or outer.no_endpoints}).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/zrok.v1+json")
                self.send_header("Content-Length", str(len(out)))
                self.end_headers()
                self.wfile.write(out)

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def close(self):
        self.server.shutdown()
        self.server.server_close()


@pytest.fixture
def controller():
    c = FixtureController()
    yield c
    c.close()


@pytest.fixture
def root(controller, tmp_path, monkeypatch):
    monkeypatch.delenv("ZROK2_DEFAULT_NAMESPACE", raising=False)
    return Root(meta=Metadata(V=V, RootPath=str(tmp_path)), cfg=Config(ApiEndpoint=controller.url),
                env=Environment(Token="test-account-token", ZitiIdentity="test-ziti-id", ApiEndpoint=controller.url))


@pytest.fixture
def no_exit_handlers(monkeypatch):
    """Collects the exit handlers a share registers instead of running them at interpreter exit."""
    handlers = []
    monkeypatch.setattr("atexit.register", lambda fn, *a, **kw: handlers.append(fn) or fn)
    return handlers


def public_request(**kw):
    return model.ShareRequest(BackendMode=model.PROXY_BACKEND_MODE, ShareMode=model.PUBLIC_SHARE_MODE,
                              Target=TARGET, **kw)


# every field a share request may carry in v2, by its wire name
SHARE_REQUEST_FIELDS = {"envZId", "shareMode", "nameSelections", "privateShareToken", "backendMode", "target",
                        "authScheme", "basicAuthUsers", "oauthProvider", "oauthEmailDomains", "oauthRefreshInterval",
                        "permissionMode", "accessGrants"}


class TestPublicShareRequest:
    def test_explicit_namespace_selection(self, root, controller):
        share = CreateShare(root, public_request(NameSelections=[NameSelection(NamespaceToken="public")]))

        assert controller.shares == [{
            "envZId": "test-ziti-id", "shareMode": "public", "backendMode": "proxy", "target": TARGET,
            "authScheme": "none", "permissionMode": "open", "accessGrants": [], "oauthEmailDomains": [],
            "nameSelections": [{"namespaceToken": "public", "name": ""}],
        }]
        assert share.FrontendEndpoints == ["tok123.public.example"]

    def test_named_and_several_selections_are_kept_in_order(self, root, controller):
        share = CreateShare(root, public_request(NameSelections=[NameSelection(NamespaceToken="team", Name="mine"),
                                                                 NameSelection(NamespaceToken="public")]))

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "team", "name": "mine"},
                                                          {"namespaceToken": "public", "name": ""}]
        assert share.FrontendEndpoints == ["mine.team.example", "tok123.public.example"]

    def test_no_selection_is_sent_as_none(self, root, controller):
        # the low-level call sends what it is given, as the Go SDK does; ProxyShare and the CLI choose a default
        share = CreateShare(root, public_request())

        assert "nameSelections" not in controller.shares[0]
        assert share.FrontendEndpoints == []

    def test_every_field_sent_is_one_the_api_declares(self, root, controller):
        CreateShare(root, public_request(NameSelections=[NameSelection(NamespaceToken="public")],
                                         OauthProvider="github", OauthEmailAddressPatterns=["*@example.com"],
                                         OauthAuthorizationCheckInterval="90m", PermissionMode="closed",
                                         AccessGrants=["a@example.com"], BasicAuth=["u:p"]))

        assert set(controller.shares[0]) <= SHARE_REQUEST_FIELDS

    def test_oauth_check_interval_is_sent_as_the_refresh_interval(self, root, controller):
        CreateShare(root, public_request(NameSelections=[NameSelection(NamespaceToken="public")],
                                         OauthProvider="github", OauthAuthorizationCheckInterval="90m"))

        sent = controller.shares[0]
        assert sent["authScheme"] == "oauth"
        assert sent["oauthProvider"] == "github"
        assert sent["oauthRefreshInterval"] == "90m"

    def test_empty_oauth_check_interval_is_not_sent(self, root, controller):
        CreateShare(root, public_request(NameSelections=[NameSelection(NamespaceToken="public")],
                                         OauthProvider="github"))

        assert "oauthRefreshInterval" not in controller.shares[0]

    @pytest.mark.parametrize("selections", [[], [NameSelection(NamespaceToken="public")]])
    def test_frontends_are_refused_not_dropped(self, root, controller, selections):
        with pytest.raises(ValueError, match="Frontends is not supported by zrok v2"):
            CreateShare(root, public_request(Frontends=["public"], NameSelections=selections))

        assert controller.requests == []

    @pytest.mark.parametrize("selections", [[], [NameSelection(NamespaceToken="public")]])
    def test_unique_name_is_refused_not_dropped(self, root, controller, selections):
        with pytest.raises(ValueError,
                           match=r"UniqueName is not supported .*NameSelections=\[NameSelection\(NamespaceToken="):
            CreateShare(root, public_request(UniqueName="mine", NameSelections=selections))

        assert controller.requests == []


class TestShareResponse:
    @pytest.mark.parametrize("no_endpoints", [None, []], ids=["null", "empty"])
    @pytest.mark.parametrize("mode", [model.PUBLIC_SHARE_MODE, model.PRIVATE_SHARE_MODE])
    def test_no_endpoint_is_an_empty_list(self, root, controller, no_endpoints, mode):
        controller.no_endpoints = no_endpoints
        share = CreateShare(root, model.ShareRequest(BackendMode=model.PROXY_BACKEND_MODE, ShareMode=mode,
                                                     Target=TARGET))

        assert share.FrontendEndpoints == []

    @pytest.mark.parametrize("endpoints,expected", [(None, []), ([], []), (["a.public.example"], ["a.public.example"])],
                             ids=["null", "empty", "one"])
    def test_content_type_fallback_reads_the_endpoints(self, root, monkeypatch, endpoints, expected):
        # the fallback for a client that cannot read application/zrok.v1+json parses the body itself
        def refuse(self, **kw):
            raise ApiException(status=201, reason="Unsupported content type: application/zrok.v1+json",
                               body=json.dumps({"shareToken": "tok123", "frontendProxyEndpoints": endpoints}))
        monkeypatch.setattr(ShareApi, "share_with_http_info", refuse)

        share = CreateShare(root, public_request(NameSelections=[NameSelection(NamespaceToken="public")]))

        assert share.Token == "tok123"
        assert share.FrontendEndpoints == expected


class TestPrivateShareRequest:
    def test_private_share_sends_its_target_and_no_selection(self, root, controller):
        share = CreateShare(root, model.ShareRequest(BackendMode=model.TCP_TUNNEL_BACKEND_MODE,
                                                     ShareMode=model.PRIVATE_SHARE_MODE,
                                                     Target="tcp://localhost:25565"))

        assert controller.shares == [{
            "envZId": "test-ziti-id", "shareMode": "private", "backendMode": "tcpTunnel",
            "target": "tcp://localhost:25565", "authScheme": "none", "permissionMode": "open", "accessGrants": [],
        }]
        assert share.Token == "tok123"
        assert share.FrontendEndpoints == []

    def test_private_share_ignores_frontends_as_before(self, root, controller):
        CreateShare(root, model.ShareRequest(BackendMode=model.PROXY_BACKEND_MODE, ShareMode=model.PRIVATE_SHARE_MODE,
                                             Target=TARGET, Frontends=["public"]))

        assert controller.shares[0]["shareMode"] == "private"
        assert "nameSelections" not in controller.shares[0]

    def test_private_share_ignores_a_unique_name_as_before(self, root, controller):
        share = CreateShare(root, model.ShareRequest(BackendMode=model.PROXY_BACKEND_MODE,
                                                     ShareMode=model.PRIVATE_SHARE_MODE, Target=TARGET,
                                                     UniqueName="mine"))

        assert set(controller.shares[0]) <= SHARE_REQUEST_FIELDS
        assert share.Token == "tok123"


class TestProxyShareCreate:
    def test_public_default_selects_the_public_namespace(self, root, controller, no_exit_handlers):
        shr = proxy.ProxyShare.create(root=root, target=TARGET)

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "public", "name": ""}]
        assert controller.shares[0]["target"] == TARGET
        assert shr.endpoints == ["tok123.public.example"]
        assert len(no_exit_handlers) == 1

    def test_public_default_follows_the_configured_namespace(self, root, controller, no_exit_handlers):
        root.cfg.DefaultNamespace = "team"
        proxy.ProxyShare.create(root=root, target=TARGET)

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "team", "name": ""}]

    def test_public_default_follows_the_environment_variable(self, root, controller, no_exit_handlers, monkeypatch):
        root.cfg.DefaultNamespace = "team"
        monkeypatch.setenv("ZROK2_DEFAULT_NAMESPACE", "other")
        proxy.ProxyShare.create(root=root, target=TARGET)

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "other", "name": ""}]

    def test_public_default_can_name_a_share(self, root, controller, no_exit_handlers, monkeypatch):
        monkeypatch.setenv("ZROK2_DEFAULT_NAMESPACE", "team:mine")
        shr = proxy.ProxyShare.create(root=root, target=TARGET)

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "team", "name": "mine"}]
        assert shr.endpoints == ["mine.team.example"]

    def test_a_v1_default_frontend_alone_is_refused(self, root, controller, no_exit_handlers):
        root.cfg.DefaultFrontend = "my-custom-frontend"
        with pytest.raises(ValueError, match="sets the zrok v1 default_frontend 'my-custom-frontend'.*"
                                             "zrok2 config set defaultNamespace"):
            proxy.ProxyShare.create(root=root, target=TARGET)

        assert controller.requests == []
        assert no_exit_handlers == []

    def test_explicit_selections_win_over_a_v1_default_frontend(self, root, controller, no_exit_handlers):
        root.cfg.DefaultFrontend = "my-custom-frontend"
        proxy.ProxyShare.create(root=root, target=TARGET, name_selections=[NameSelection(NamespaceToken="team")])

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "team", "name": ""}]

    def test_a_configured_v2_default_wins_over_a_v1_default_frontend(self, root, controller, no_exit_handlers):
        root.cfg.DefaultFrontend = "my-custom-frontend"
        root.cfg.DefaultNamespace = "team"
        proxy.ProxyShare.create(root=root, target=TARGET)

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "team", "name": ""}]

    def test_the_v2_environment_variable_wins_over_a_v1_default_frontend(self, root, controller, no_exit_handlers,
                                                                          monkeypatch):
        root.cfg.DefaultFrontend = "my-custom-frontend"
        monkeypatch.setenv("ZROK2_DEFAULT_NAMESPACE", "other")
        proxy.ProxyShare.create(root=root, target=TARGET)

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "other", "name": ""}]

    @pytest.mark.parametrize("selections", [None, [NameSelection(NamespaceToken="public", Name="mine")]])
    def test_a_public_unique_name_is_refused_before_any_request(self, root, controller, no_exit_handlers,
                                                                selections):
        with pytest.raises(ValueError, match=r"unique_name is not supported .* name_selections=\[NameSelection\("):
            proxy.ProxyShare.create(root=root, target=TARGET, unique_name="mine", name_selections=selections)

        assert controller.requests == []
        assert no_exit_handlers == []

    def test_private_name_selections_are_refused_before_any_request(self, root, controller, no_exit_handlers):
        with pytest.raises(ValueError, match="name_selections apply only to a public share"):
            proxy.ProxyShare.create(root=root, target=TARGET, share_mode=model.PRIVATE_SHARE_MODE,
                                    name_selections=[NameSelection(NamespaceToken="public")])

        assert controller.requests == []

    def test_a_named_public_share_is_released_at_exit(self, root, controller, no_exit_handlers):
        shr = proxy.ProxyShare.create(root=root, target=TARGET,
                                      name_selections=[NameSelection(NamespaceToken="public", Name="mine")])

        assert shr.endpoints == ["mine.public.example"]
        assert len(no_exit_handlers) == 1
        assert controller.unshares == []

        no_exit_handlers[0]()

        assert controller.unshares == [{"envZId": "test-ziti-id", "shareToken": "tok123"}]

    def test_explicit_selections_are_kept(self, root, controller, no_exit_handlers):
        shr = proxy.ProxyShare.create(root=root, target=TARGET,
                                      name_selections=[NameSelection(NamespaceToken="team", Name="mine")])

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "team", "name": "mine"}]
        assert shr.endpoints == ["mine.team.example"]

    def test_frontends_are_refused(self, root, controller, no_exit_handlers):
        with pytest.raises(ValueError, match="frontends are not supported by zrok v2"):
            proxy.ProxyShare.create(root=root, target=TARGET, frontends=["public"])

        assert controller.shares == []

    def test_frontends_are_refused_before_a_named_share_is_looked_up(self, root, controller, no_exit_handlers):
        with pytest.raises(ValueError, match="frontends are not supported by zrok v2"):
            proxy.ProxyShare.create(root=root, target=TARGET, unique_name="mine", frontends=["public"])

        assert controller.requests == []
        assert no_exit_handlers == []

    def test_private_proxy_share_ignores_frontends_as_before(self, root, controller, no_exit_handlers):
        proxy.ProxyShare.create(root=root, target=TARGET, share_mode=model.PRIVATE_SHARE_MODE, frontends=["public"])

        assert "nameSelections" not in controller.shares[0]
        assert controller.shares[0]["target"] == TARGET

    def test_positional_arguments_keep_their_places(self, root, controller, no_exit_handlers):
        shr = proxy.ProxyShare.create(root, TARGET, model.PUBLIC_SHARE_MODE, None, None, False)

        assert shr.verify_ssl is False
        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "public", "name": ""}]

    def test_private_proxy_share_selects_nothing(self, root, controller, no_exit_handlers):
        shr = proxy.ProxyShare.create(root=root, target=TARGET, share_mode=model.PRIVATE_SHARE_MODE)

        assert controller.shares[0]["shareMode"] == "private"
        assert "nameSelections" not in controller.shares[0]
        assert controller.shares[0]["target"] == TARGET
        assert shr.endpoints == []


@pytest.fixture
def example_runtime(root, monkeypatch, no_exit_handlers):
    """Lets an example script run its share creation against the fixture: get_root() returns the fixture's root and
    the decorated server returns at once instead of binding through OpenZiti."""
    common = types.ModuleType("common")
    common.get_root = lambda: root
    monkeypatch.setitem(sys.modules, "common", common)

    decor = types.ModuleType("zrok2.decor")

    class Opts:
        def __init__(self, **kw):
            self.__dict__.update(kw)

    decor.Opts = Opts
    decor.zrok = lambda opts: (lambda fn: (lambda *a, **kw: None))
    monkeypatch.setitem(sys.modules, "zrok2.decor", decor)
    monkeypatch.setattr(importlib.import_module("zrok2"), "decor", decor, raising=False)
    monkeypatch.setattr(proxy.ProxyShare, "run", lambda self: None)
    return no_exit_handlers


class TestPublicExamples:
    def test_http_server_selects_the_default_namespace(self, controller, example_runtime, capsys):
        runpy.run_path(str(EXAMPLES / "http-server" / "server.py"), run_name="__main__")

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "public", "name": ""}]
        assert controller.shares[0]["target"] == "http-server"
        assert "Access server at the following endpoints:  tok123.public.example" in capsys.readouterr().out
        assert len(example_runtime) == 1  # the share is deleted on exit

    def test_proxy_selects_the_default_namespace(self, controller, example_runtime, monkeypatch, caplog):
        monkeypatch.setattr(sys, "argv", ["proxy.py", TARGET])
        with caplog.at_level(logging.INFO):
            runpy.run_path(str(EXAMPLES / "proxy" / "proxy.py"), run_name="__main__")

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "public", "name": ""}]
        assert controller.shares[0]["target"] == TARGET
        assert "Access proxy at: tok123.public.example" in caplog.text

    def test_http_server_uses_a_named_default(self, controller, example_runtime, monkeypatch, capsys):
        monkeypatch.setenv("ZROK2_DEFAULT_NAMESPACE", "team:mine")
        runpy.run_path(str(EXAMPLES / "http-server" / "server.py"), run_name="__main__")

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "team", "name": "mine"}]
        assert "Access server at the following endpoints:  mine.team.example" in capsys.readouterr().out

    def test_proxy_takes_namespaces_from_its_arguments(self, controller, example_runtime, monkeypatch):
        monkeypatch.setattr(sys, "argv", ["proxy.py", TARGET, "--namespace", "team:mine", "--namespace", "public"])
        runpy.run_path(str(EXAMPLES / "proxy" / "proxy.py"), run_name="__main__")

        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "team", "name": "mine"},
                                                          {"namespaceToken": "public", "name": ""}]
        assert len(example_runtime) == 1  # the share is released on exit; the name is not touched

    def test_proxy_has_no_unique_name_option(self, controller, example_runtime, monkeypatch):
        monkeypatch.setattr(sys, "argv", ["proxy.py", TARGET, "--unique-name", "mine"])
        with pytest.raises(SystemExit) as exited:
            runpy.run_path(str(EXAMPLES / "proxy" / "proxy.py"), run_name="__main__")

        assert exited.value.code == 2
        assert controller.requests == []

    def test_http_server_refuses_a_v1_default_frontend(self, root, controller, example_runtime, capsys):
        root.cfg.DefaultFrontend = "my-custom-frontend"
        with pytest.raises(SystemExit) as exited:
            runpy.run_path(str(EXAMPLES / "http-server" / "server.py"), run_name="__main__")

        assert exited.value.code == 1
        assert "zrok2 config set defaultNamespace" in capsys.readouterr().out
        assert controller.requests == []

    def test_proxy_refuses_a_v1_default_frontend(self, root, controller, example_runtime, monkeypatch):
        root.cfg.DefaultFrontend = "my-custom-frontend"
        monkeypatch.setattr(sys, "argv", ["proxy.py", TARGET])
        with pytest.raises(ValueError, match="zrok2 config set defaultNamespace"):
            runpy.run_path(str(EXAMPLES / "proxy" / "proxy.py"), run_name="__main__")

        assert controller.requests == []


def notebook_code(path):
    """The notebook's code cells, without shell escapes such as '! pip install'."""
    cells = json.loads(path.read_text())["cells"]
    return ["".join(line for line in c["source"] if not line.lstrip().startswith("!"))
            for c in cells if c["cell_type"] == "code"]


class TestProxyNotebook:
    def test_default_cells_create_and_release_a_public_share(self, root, controller, example_runtime, monkeypatch,
                                                             capsys):
        monkeypatch.setattr("zrok2.environment.root.Load", lambda: root)
        scope = {"__name__": "__notebook__"}
        for code in notebook_code(EXAMPLES / "proxy" / "proxy.ipynb"):
            exec(compile(code, "proxy.ipynb", "exec"), scope)

        assert "unique_name" not in scope
        assert controller.shares[0]["shareMode"] == "public"
        assert controller.shares[0]["nameSelections"] == [{"namespaceToken": "public", "name": ""}]
        assert controller.shares[0]["target"] == "http://127.0.0.1:8000/"
        assert "Access proxy at: tok123.public.example" in capsys.readouterr().out
        assert len(example_runtime) == 1

        example_runtime[0]()

        assert controller.unshares == [{"envZId": "test-ziti-id", "shareToken": "tok123"}]

    def test_private_cells_select_nothing(self, root, controller, example_runtime, monkeypatch):
        monkeypatch.setattr("zrok2.environment.root.Load", lambda: root)
        scope = {"__name__": "__notebook__"}
        for code in notebook_code(EXAMPLES / "proxy" / "proxy.ipynb"):
            code = code.replace('share_mode = "public"', 'share_mode = "private"')
            exec(compile(code, "proxy.ipynb", "exec"), scope)

        assert controller.shares[0]["shareMode"] == "private"
        assert "nameSelections" not in controller.shares[0]


# calls that still pass a keyword their generated model does not declare. each is a separate, known defect with its
# own roadmap card; this list may only shrink.
KNOWN_UNDECLARED = {
    ("zrok2/overview.py", "Share", "frontend_selection"),
    ("zrok2/overview.py", "Share", "frontend_endpoint"),
    ("zrok2/overview.py", "Share", "backend_proxy_endpoint"),
    ("zrok2/overview.py", "Share", "reserved"),
    ("zrok2/share.py", "UnshareRequest", "reserved"),
}


def test_generated_models_get_only_declared_keywords():
    """pydantic drops a keyword the generated model does not declare, so a misnamed field never reaches the API."""
    src = SDK / "src"
    found = set()
    for path in sorted((src / "zrok2").rglob("*.py")):
        tree = ast.parse(path.read_text())
        imported = {}
        for node in ast.walk(tree):
            if isinstance(node, ast.ImportFrom) and node.module and node.module.startswith("zrok_api.models"):
                for alias in node.names:
                    imported[alias.asname or alias.name] = (node.module, alias.name)
        for node in ast.walk(tree):
            if isinstance(node, ast.Call) and isinstance(node.func, ast.Name) and node.func.id in imported:
                module, name = imported[node.func.id]
                fields = getattr(importlib.import_module(module), name).model_fields
                declared = set(fields) | {f.alias for f in fields.values() if f.alias}
                for kw in node.keywords:
                    if kw.arg and kw.arg not in declared:
                        found.add((path.relative_to(src).as_posix(), name, kw.arg))
    assert found - KNOWN_UNDECLARED == set(), "undeclared keywords reach generated models"
    assert KNOWN_UNDECLARED - found == set(), "a known defect is fixed; remove it from KNOWN_UNDECLARED"


@pytest.mark.parametrize("value,token,name", [
    ("public", "public", ""),
    ("team:mine", "team", "mine"),
    ("team:", "team", ""),
    # as the go sdk's ParseNameSelection: only the first ':' separates
    ("team:a:b", "team", "a:b"),
])
def test_parse_name_selection(value, token, name):
    assert model.ParseNameSelection(value) == NameSelection(NamespaceToken=token, Name=name)

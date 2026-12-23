from dataclasses import dataclass, field
from typing import NamedTuple
from .dirs import identityFile, identitiesDir, rootDir, configFile, environmentFile, metadataFile
import os
import json
import sys
import zrok_api as zrok
from zrok_api.configuration import Configuration
from zrok_api.models.client_version_check_request import ClientVersionCheckRequest

V = "v2.0"


@dataclass
class Metadata:
    V: str = ""
    RootPath: str = ""


@dataclass
class Config:
    ApiEndpoint: str = ""
    # a v1 setting, read for compatibility only. v2 shares select namespaces, not frontends; see DefaultNamespace.
    DefaultFrontend: str = ""
    DefaultNamespace: str = ""


@dataclass
class Environment:
    Token: str = ""
    ZitiIdentity: str = ""
    ApiEndpoint: str = ""


class ApiEndpoint(NamedTuple):
    endpoint: str
    frm: str


class DefaultNamespace(NamedTuple):
    namespace: str
    frm: str


@dataclass
class Root:
    meta: Metadata = field(default_factory=Metadata)
    cfg: Config = field(default_factory=Config)
    env: Environment = field(default_factory=Environment)

    def HasConfig(self) -> bool:
        return self.cfg != Config()

    def Client(self) -> zrok.ApiClient:
        apiEndpoint = self.ApiEndpoint()

        cfg = Configuration()
        cfg.host = apiEndpoint[0] + "/api/v2"

        # Update: Configure authentication token
        # The token needs to be set with 'key' instead of 'x-token'
        # This matches the securityDefinitions in the OpenAPI spec
        cfg.api_key["key"] = self.env.Token

        # Create the API client with the configured authentication
        auth_client = zrok.ApiClient(configuration=cfg)
        self.client_version_check(auth_client)

        return auth_client

    def ApiEndpoint(self) -> ApiEndpoint:
        apiEndpoint = "https://api-v2.zrok.io"
        frm = "binary"

        if self.cfg.ApiEndpoint != "":
            apiEndpoint = self.cfg.ApiEndpoint
            frm = "config"

        env = os.getenv("ZROK2_API_ENDPOINT", "")
        if env:
            apiEndpoint = env
            frm = "ZROK2_API_ENDPOINT"
        elif os.getenv("ZROK_API_ENDPOINT", ""):
            env = os.getenv("ZROK_API_ENDPOINT", "")
            apiEndpoint = env
            frm = "ZROK_API_ENDPOINT"
            print("WARNING: ZROK_API_ENDPOINT is deprecated, use ZROK2_API_ENDPOINT instead",
                  file=sys.stderr)

        if self.IsEnabled():
            apiEndpoint = self.env.ApiEndpoint
            frm = "env"

        return ApiEndpoint(apiEndpoint.rstrip("/"), frm)

    def DefaultNamespace(self) -> DefaultNamespace:
        """The name selection a public share uses when none is given, as the zrok2 CLI resolves it: 'public',
        overridden by the configuration's default_namespace, overridden in turn by ZROK2_DEFAULT_NAMESPACE. The value
        has the form '<namespaceToken>[:<name>]'; model.ParseNameSelection converts it."""
        namespace = "public"
        frm = "binary"

        if self.cfg is not None and self.cfg.DefaultNamespace != "":
            namespace = self.cfg.DefaultNamespace
            frm = "config"

        env = os.getenv("ZROK2_DEFAULT_NAMESPACE", "")
        if env:
            namespace = env
            frm = "ZROK2_DEFAULT_NAMESPACE"

        return DefaultNamespace(namespace, frm)

    def IsEnabled(self) -> bool:
        return self.env != Environment()

    def PublicIdentityName(self) -> str:
        return "public"

    def EnvironmentIdentityName(self) -> str:
        return "environment"

    def ZitiIdentityNamed(self, name: str) -> str:
        return identityFile(name)

    def SetEnvironment(self, env: Environment) -> None:
        ef = environmentFile()
        os.makedirs(os.path.dirname(ef), exist_ok=True)
        data = {
            "zrok_token": env.Token,
            "ziti_identity": env.ZitiIdentity,
            "api_endpoint": env.ApiEndpoint,
        }
        with open(ef, "w") as f:
            json.dump(data, f, indent=2)
        self.env = env

    def SaveZitiIdentityNamed(self, name: str, cfg: str) -> None:
        idd = identitiesDir()
        os.makedirs(idd, exist_ok=True)
        idf = identityFile(name)
        with open(idf, "w") as f:
            f.write(cfg)

    def DeleteEnvironment(self) -> None:
        ef = environmentFile()
        if os.path.isfile(ef):
            os.remove(ef)
        idf = identityFile(self.EnvironmentIdentityName())
        if os.path.isfile(idf):
            os.remove(idf)
        self.env = Environment()

    def client_version_check(self, zrock_client):
        """Check if the client version is compatible with the API."""
        metadata_api = zrok.MetadataApi(zrock_client)
        try:
            # Perform version check using the client_version_check method
            request = ClientVersionCheckRequest(client_version=V)
            response = metadata_api.client_version_check_with_http_info(
                body=request,
            )

            # Check if the response status code is 200 OK
            if response.status_code != 200:
                raise Exception(f"Client version check failed: Unexpected status code {response.status_code}")

            # Success case - status code is 200 and empty response body is expected
            return

        except Exception as e:
            raise Exception(f"Client version check failed: {str(e)}")


def Default() -> Root:
    r = Root()
    root = rootDir()
    r.meta = Metadata(V=V, RootPath=root)
    return r


def Assert() -> bool:
    exists = __rootExists()
    if exists:
        meta = __loadMetadata()
        return meta.V == V
    return False


def Load() -> Root:
    r = Root()
    if __rootExists():
        r.meta = __loadMetadata()
        r.cfg = __loadConfig()
        r.env = __loadEnvironment()
    else:
        r = Default()
    return r


def __rootExists() -> bool:
    mf = metadataFile()
    return os.path.isfile(mf)


def __assertMetadata():
    pass


def __loadMetadata() -> Metadata:
    mf = metadataFile()
    with open(mf) as f:
        data = json.load(f)
        return Metadata(V=data["v"])


def __loadConfig() -> Config:
    cf = configFile()
    try:
        with open(cf) as f:
            data = json.load(f)
            return Config(
                ApiEndpoint=data.get("api_endpoint", ""),
                DefaultFrontend=data.get("default_frontend", ""),
                DefaultNamespace=data.get("default_namespace", ""),
            )
    except (FileNotFoundError, json.JSONDecodeError):
        return Config()


def isEnabled() -> bool:
    ef = environmentFile()
    return os.path.isfile(ef)


def __loadEnvironment() -> Environment:
    ef = environmentFile()
    with open(ef) as f:
        data = json.load(f)
        return Environment(
            Token=data["zrok_token"],
            ZitiIdentity=data["ziti_identity"],
            ApiEndpoint=data["api_endpoint"])

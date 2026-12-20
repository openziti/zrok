from zrok2._ziti import load_environment_identity
from zrok2.environment.root import Root
import openziti


def Dialer(shrToken: str, root: Root) -> openziti.zitisock.ZitiSocket:
    # dial the share's service by name. an address dial matches only services with an intercept configuration, and
    # a share's service has none, so it finds no service and falls back to an ordinary connection to the token.
    return load_environment_identity(root).connect(shrToken)

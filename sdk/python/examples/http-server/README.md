# "http-server" SDK Example

This `http-server` example is a minimal zrok application that surfaces a basic HTTP server over a public share.

## Implementation

```python
import zrok2
from zrok2.model import ShareRequest
from common import get_root

root = get_root()
```

The `root` is a structure that contains all of the user's environment details and allows the SDK application to access the zrok service instance and the underlying OpenZiti network. `get_root`, in `examples/common.py`, loads the environment with `zrok2.environment.root.Load()`, and enables it first when it is not enabled.

```python
try:
    shr = zrok2.share.CreateShare(root=root, request=ShareRequest(
        BackendMode=zrok2.model.PROXY_BACKEND_MODE,
        ShareMode=zrok2.model.PUBLIC_SHARE_MODE,
        NameSelections=[zrok2.share.DefaultNameSelection(root)],
        Target="http-server"
    ))
    shrToken = shr.Token
    print("Access server at the following endpoints: ", "\n".join(shr.FrontendEndpoints or []))

    def removeShare():
        zrok2.share.DeleteShare(root=root, shr=shr)
        print("Deleted share")
    atexit.register(removeShare)
except Exception as e:
    print("unable to create share", e)
    sys.exit(1)
```

The `zrok2.share.CreateShare` call uses the loaded environment `root` along with the details of the share request (`zrok2.model.ShareRequest`) to create the share that will be used to access the `http-server`.

The share uses `zrok2.model.PROXY_BACKEND_MODE`, and `zrok2.model.PUBLIC_SHARE_MODE` so that it is reachable through the instance's public frontend. `NameSelections` sets the namespaces the share is reachable through. Here it is the environment's default: the `public` namespace, unless `default_namespace` in the environment's configuration or `ZROK2_DEFAULT_NAMESPACE` names another. The default has the form `<namespace token>[:<name>]`, as the `zrok2` CLI's `--name-selection` does. `zrok2.share.DefaultNameSelection` converts it, and refuses an environment that still sets the zrok v1 `default_frontend` without a v2 default, rather than guess which namespace was meant. The example prints each endpoint as a host name, `<name>.<namespace>`; the scheme and port are those of the instance's public frontend.

Next, we populate our `cfg` options for our decorator.

```python
zrok_opts['cfg'] = zrok2.decor.Opts(root=root, shrToken=shrToken, bindPort=bindPort)
```

Next, we run the server which ends up calling the following:

```python
@zrok2.decor.zrok(opts=zrok_opts)
def runApp():
    from waitress import serve
    # the port is only used to integrate zrok with frameworks that expect a "hostname:port" combo
    serve(app, port=bindPort)
```

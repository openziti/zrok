
# zrok Python Proxy Example

This demonstrates using the ProxyShare class to forward requests from the public frontend to a target URL.

## Run the Example

```bash
LOG_LEVEL=INFO python ./proxy.py http://127.0.0.1:3000
```

Expected output:

```txt
2025-01-29 06:37:00,884 - __main__ - INFO - === Starting proxy server ===
2025-01-29 06:37:00,884 - __main__ - INFO - Target URL: http://127.0.0.1:3000
2025-01-29 06:37:01,252 - __main__ - INFO - Access proxy at: 24x0pq7s6jr0.share.example.com
2025-01-29 06:37:07,981 - zrok2.proxy - INFO - Share 24x0pq7s6jr0 released
```

zrok v2 reports each endpoint as a host name, `<name>.<namespace>`. The scheme and port are those of the instance's public frontend, so on a frontend serving HTTPS on 443 the share above is at `https://24x0pq7s6jr0.share.example.com/`.

A public share is reachable through the namespaces it selects. Without `--namespace` it selects the environment's default: the `public` namespace, unless `default_namespace` in the environment's configuration or `ZROK2_DEFAULT_NAMESPACE` names another, in the form `<namespace token>[:<name>]` that the `zrok2` CLI's `--name-selection` takes. To select namespaces explicitly, repeat the option. Each value is a namespace token, optionally followed by `:` and a name you have created in it:

```bash
python ./proxy.py http://127.0.0.1:3000 --namespace public --namespace team
```

## Basic Usage

```python
from zrok2.proxy import ProxyShare
import zrok2

# Load the user's zrok environment from ~/.zrok2
zrok_env = zrok2.environment.root.Load()

# Create a temporary proxy share (will be cleaned up on exit) in the default namespace
proxy = ProxyShare.create(root=zrok_env, target="http://127.0.0.1:3000")

print(f"Public endpoints: {proxy.endpoints}")
proxy.run()
```

## Using a Name You Created

zrok v1's `unique_name` reserved a share token that persisted between runs. zrok v2 refuses it for a public share; a public share is reached at a name in a namespace instead. Create the name once, then select it each time you share:

```bash
zrok2 create name my-proxy --namespace-token public
python ./proxy.py http://127.0.0.1:3000 --namespace public:my-proxy
```

```python
from zrok2.model import NameSelection

proxy = ProxyShare.create(
    root=zrok_env,
    target="http://127.0.0.1:3000",
    name_selections=[NameSelection(NamespaceToken="public", Name="my-proxy")]
)
```

The name and the share have separate lifetimes. Each run creates a new share at `my-proxy.<namespace>` and releases it on exit. The name stays yours, ready for the next run, until you delete it with `zrok2 delete name my-proxy --namespace-token public`.

## Selecting Namespaces

`ProxyShare.create` takes `name_selections`, a list of `zrok2.model.NameSelection`, for a public share. Each names a namespace token and, optionally, a name you have created in it. A private share is not reachable through a namespace, so it refuses them. The `frontends` argument is a zrok v1 setting; zrok v2 refuses it for a public share rather than guess which namespace was meant. Without `name_selections`, an environment that still sets the zrok v1 `default_frontend` and no v2 default is refused for the same reason: set `default_namespace` with `zrok2 config set defaultNamespace <namespace token>`, or `ZROK2_DEFAULT_NAMESPACE`.

```python
from zrok2.model import NameSelection

proxy = ProxyShare.create(
    root=zrok_env,
    target="http://127.0.0.1:3000",
    name_selections=[NameSelection(NamespaceToken="public")]
)
```

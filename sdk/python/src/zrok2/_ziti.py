"""Loads the environment's OpenZiti identity for the modules that host or dial shares over OpenZiti."""
import openziti


def load_environment_identity(root):
    """The environment's OpenZiti context.

    openziti 1.5 and later return '(context, status)' from openziti.load, and earlier releases the context alone. A
    non-zero status means the identity did not load, and raises rather than handing on a context that cannot be used.
    """
    path = root.ZitiIdentityNamed(root.EnvironmentIdentityName())
    loaded = openziti.load(path)
    if not isinstance(loaded, tuple):
        return loaded
    ztx, status = loaded
    if status != 0:
        raise Exception(f"unable to load the ziti identity '{path}': {_describe(status)}")
    return ztx


def _describe(status):
    try:
        return f"'{openziti.zitilib.errorstr(status)}' (status {status})"
    except Exception:
        return f"status {status}"

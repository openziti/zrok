"""
Proxy share management functionality for the zrok SDK.
"""

import atexit
import logging
import urllib.parse
from dataclasses import dataclass
from typing import Any, Dict, List, Optional

import requests
from flask import Flask, Response, request
from waitress import serve
from zrok2.environment.root import Root
from zrok2.model import (PROXY_BACKEND_MODE, PUBLIC_SHARE_MODE, PRIVATE_SHARE_MODE, NameSelection,  # noqa: E501
                         Share, ShareRequest)
from zrok2.overview import Overview
from zrok2.share import CreateShare, DefaultNameSelection, ReleaseReservedShare

import zrok2

logger = logging.getLogger(__name__)

# List of hop-by-hop headers that should not be returned to the viewer
HOP_BY_HOP_HEADERS = {
    'connection',
    'keep-alive',
    'proxy-authenticate',
    'proxy-authorization',
    'te',
    'trailers',
    'transfer-encoding',
    'upgrade'
}

# The proxy only listens on the zrok socket, the port used to initialize the Waitress server is not actually bound or
# listening
DUMMY_PORT = 18081


def _target_url(target: str, path: str) -> str:
    target_parts = urllib.parse.urlsplit(target)
    if not target_parts.scheme or not target_parts.netloc:
        raise ValueError("proxy target must include a scheme and host")

    path_parts = urllib.parse.urlsplit(path)
    if path_parts.scheme or path_parts.netloc:
        raise ValueError("absolute proxy paths are not allowed")

    url = urllib.parse.urljoin(target, path)
    url_parts = urllib.parse.urlsplit(url)
    if url_parts.scheme != target_parts.scheme or url_parts.netloc != target_parts.netloc:
        raise ValueError("proxy path escapes configured target")

    return url


@dataclass
class ProxyShare:
    """Represents a proxy share with its configuration and state."""
    root: Root
    share: Share
    target: str
    unique_name: Optional[str] = None
    _cleanup_registered: bool = False
    _app: Optional[Flask] = None
    verify_ssl: bool = True

    @classmethod
    def create(cls, root: Root, target: str, share_mode: str = PUBLIC_SHARE_MODE, unique_name: Optional[str] = None,
               frontends: Optional[List[str]] = None, verify_ssl: bool = True,
               name_selections: Optional[List[NameSelection]] = None) -> 'ProxyShare':
        """
        Create a new proxy share. A share created here is released at exit unless it is a private share with a
        unique_name.

        Args:
            root: The zrok root environment
            target: Target URL or service to proxy to
            unique_name: zrok v1 only. Refused for a public share; to reach a public share at a name you have
                created, select it with name_selections. Kept for a private share as before.
            frontends: Not supported by zrok v2, which selects namespaces instead; refused for a public share and
                ignored for a private one
            verify_ssl: Whether to verify SSL certificates when forwarding requests.
            name_selections: The namespaces, and optionally names, a public share is reachable through. Without
                them a public share uses zrok2.share.DefaultNameSelection. Refused for a private share.

        Returns:
            ProxyShare instance configured with the created share
        """
        # refusals come before any lookup or request. a v1 frontend name is not a namespace token, so a public share
        # refuses it rather than reinterpreting it; a private share ignores it, as before. a public share's unique
        # name would never reach the controller, and the share it named would not be released at exit.
        if share_mode == PUBLIC_SHARE_MODE:
            if frontends:
                raise ValueError("frontends are not supported by zrok v2; select namespaces with name_selections, "
                                 "for example [NameSelection(NamespaceToken='public')]")
            if unique_name:
                raise ValueError("unique_name is not supported for a public share by zrok v2; to reach the share at a "
                                 "name you have created (zrok2 create name), select it: "
                                 "name_selections=[NameSelection(NamespaceToken='<namespace>', Name='<name>')]")
        elif name_selections:
            raise ValueError("name_selections apply only to a public share; a private share is not reachable "
                             "through a namespace")

        # First check if we have an existing reserved share with this name (private shares only)
        if unique_name:
            existing_share = cls._find_existing_share(root, unique_name)
            if existing_share:
                logger.debug(f"Found existing share with token: {existing_share.Token}")
                return cls(
                    root=root,
                    share=existing_share,
                    target=target,
                    unique_name=unique_name,
                    verify_ssl=verify_ssl
                )

        # Compose the share request
        selections = list(name_selections or [])
        if share_mode == PUBLIC_SHARE_MODE and not selections:
            selections = [DefaultNameSelection(root)]

        share_request = ShareRequest(
            BackendMode=PROXY_BACKEND_MODE,
            ShareMode=share_mode,
            Target=target,
            NameSelections=selections,
            Reserved=True
        )
        if unique_name:
            share_request.UniqueName = unique_name

        # Create the share
        share = CreateShare(root=root, request=share_request)
        if share_mode == PUBLIC_SHARE_MODE:
            logger.debug(f"Created new proxy share with endpoints: {', '.join(share.FrontendEndpoints or [])}")
        elif share_mode == PRIVATE_SHARE_MODE:
            logger.debug(f"Created new private share with token: {share.Token}")

        # Create class instance and setup cleanup-at-exit if we reserved a random share token
        instance = cls(
            root=root,
            share=share,
            target=target,
            unique_name=unique_name,
            verify_ssl=verify_ssl
        )
        if not unique_name:
            instance.register_cleanup()
        return instance

    @staticmethod
    def _find_existing_share(root: Root, unique_name: str) -> Optional[Share]:
        """Find an existing share with the given unique name."""
        overview = Overview.create(root=root)
        for env in overview.environments:
            if env.environment.z_id == root.env.ZitiIdentity:
                for share in env.shares:
                    if share.share_token == unique_name:
                        return Share(Token=share.share_token, FrontendEndpoints=[share.frontend_endpoint])
        return None

    def register_cleanup(self):
        """Register cleanup handler to release randomly generated shares on exit."""
        if not self._cleanup_registered:
            def cleanup():
                try:
                    ReleaseReservedShare(root=self.root, shr=self.share)
                    logger.info(f"Share {self.share.Token} released")
                except Exception as e:
                    logger.error(f"Error during cleanup: {e}")

            # Register for normal exit only
            atexit.register(cleanup)
            self._cleanup_registered = True
            return cleanup  # Return the cleanup function for reuse

    def _create_app(self) -> Flask:
        """Create and configure the Flask app for proxying."""
        app = Flask(__name__)

        @app.route('/', defaults={'path': ''}, methods=['GET', 'POST', 'PUT', 'DELETE', 'PATCH', 'OPTIONS'])
        @app.route('/<path:path>', methods=['GET', 'POST', 'PUT', 'DELETE', 'PATCH', 'OPTIONS'])
        def proxy(path):
            try:
                url = _target_url(self.target, path)
            except ValueError:
                return Response("bad proxy path", status=400)

            # Forward the request
            resp = requests.request(
                method=request.method,
                url=url,
                headers={key: value for (key, value) in request.headers
                         if key.lower() not in HOP_BY_HOP_HEADERS},
                data=request.get_data(),
                cookies=request.cookies,
                allow_redirects=False,
                stream=True,
                verify=self.verify_ssl
            )

            # Create the response
            excluded_headers = HOP_BY_HOP_HEADERS.union({'host'})
            headers = [(name, value) for (name, value) in resp.raw.headers.items()
                       if name.lower() not in excluded_headers]

            return Response(
                resp.iter_content(chunk_size=10*1024),
                status=resp.status_code,
                headers=headers
            )
        return app

    def run(self):
        """Run the proxy server."""
        if not self._app:
            self._app = self._create_app()

        zrok_opts: Dict[str, Any] = {}
        zrok_opts['cfg'] = zrok2.decor.Opts(root=self.root, shrToken=self.token, bindPort=DUMMY_PORT)

        @zrok2.decor.zrok(opts=zrok_opts)
        def run_server():
            serve(self._app, port=DUMMY_PORT, _quiet=True)

        run_server()

    @property
    def endpoints(self) -> List[str]:
        """Get the frontend endpoints for this share."""
        return self.share.FrontendEndpoints

    @property
    def token(self) -> str:
        """Get the share token."""
        return self.share.Token

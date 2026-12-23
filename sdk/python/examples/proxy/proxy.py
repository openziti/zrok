#!/usr/bin/env python3

"""
Example of using zrok's proxy facility to create an HTTP proxy server.

This example demonstrates how to:
1. Create a proxy share, optionally at a name you have created in a namespace
2. Handle HTTP requests/responses through the proxy
3. Release the share on exit
"""

import argparse
import logging
import sys
import os

sys.path.insert(0, os.path.join(os.path.dirname(__file__), '..'))
from common import get_root  # noqa: E402
from zrok2.model import ParseNameSelection  # noqa: E402
from zrok2.proxy import ProxyShare  # noqa: E402

# Setup logging
logging.basicConfig(
    level=logging.INFO,
    format='%(asctime)s - %(name)s - %(levelname)s - %(message)s'
)
logger = logging.getLogger(__name__)


def main():
    """Main entry point."""
    parser = argparse.ArgumentParser(description='Start a zrok proxy server')
    parser.add_argument('target_url', help='Target URL to proxy requests to')
    parser.add_argument('--namespace', action='append', dest='namespaces', metavar='TOKEN[:NAME]',
                        help='Namespace token, and optionally a name created in it, for a public share; repeat for '
                             'more (default: the environment\'s default namespace)')
    parser.add_argument('-k', '--insecure', action='store_false', dest='verify_ssl', default=True,
                        help='Skip SSL verification')
    parser.add_argument('-s', '--share-mode', default='public', choices=['public', 'private'],
                        help='Share mode (default: public)')
    args = parser.parse_args()

    logger.info("=== Starting proxy server ===")
    logger.info(f"Target URL: {args.target_url}")
    logger.info(f"Share mode: {args.share_mode}")

    root = get_root()
    proxy_share = ProxyShare.create(
        root=root,
        target=args.target_url,
        share_mode=args.share_mode,
        verify_ssl=args.verify_ssl,
        name_selections=[ParseNameSelection(ns) for ns in args.namespaces or []]
    )

    # Log access information and start the proxy. zrok v2 returns each endpoint as a host name; the frontend's
    # scheme and port are the instance's.
    if args.share_mode == "public":
        logger.info(f"Access proxy at: {', '.join(proxy_share.endpoints or [])}")
    elif args.share_mode == "private":
        logger.info(f"Run a private access frontend: 'zrok access private {proxy_share.token}'")
    proxy_share.run()


if __name__ == '__main__':
    main()

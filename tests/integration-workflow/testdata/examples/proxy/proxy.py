#!/usr/bin/env python3
"""Fake proxy example: logs its target before its endpoint, as the real one does, and forwards GETs to the target."""

import logging
import os
import sys
import urllib.request

sys.path.insert(0, os.path.join(os.path.dirname(__file__), '..'))
import fakeexample as fx  # noqa: E402

import openziti  # noqa: E402,F401  the real example fails here without the native SDK
import zrok2.proxy  # noqa: E402,F401

logging.basicConfig(level=logging.INFO, format='%(asctime)s - %(name)s - %(levelname)s - %(message)s')
logger = logging.getLogger(__name__)

target = sys.argv[1]
m = fx.mode("proxy")
logger.info("=== Starting proxy server ===")
logger.info(f"Target URL: {target}")
logger.info("Share mode: public")
fx.require_environment()
fx.before_ready(m)


def body(path):
    with urllib.request.urlopen(target + path, timeout=5) as r:
        data = r.read()
    return b"altered " + data if m == "wrong-content" else data


srv, host = fx.frontend("proxy", body, m)
logger.info(f"Access proxy at: {', '.join(fx.endpoints(host, m, target))}")
fx.run(srv, m)

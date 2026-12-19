#!/usr/bin/env python3
"""Fake http-server example: prints its endpoint on stdout and answers with the real example's response."""

import os
import sys

sys.path.insert(0, os.path.join(os.path.dirname(__file__), '..'))
import fakeexample as fx  # noqa: E402

import openziti  # noqa: E402,F401
import zrok2.decor  # noqa: E402,F401

m = fx.mode("http-server")
fx.require_environment()
fx.before_ready(m)

response = b"Look! It's not zrok!" if m == "wrong-content" else b"Look! It's zrok!"
srv, url = fx.frontend(lambda path: response)
print("Access server at the following endpoints: ", fx.endpoint(url, m))
fx.run(srv, m)

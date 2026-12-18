"""Tests for zrok2.listener."""

import sys
from unittest.mock import MagicMock, patch

try:
    import openziti  # noqa: F401
except ImportError:
    sys.modules["openziti"] = MagicMock()

from zrok2.listener import Listener


def test_listener_binds_loaded_context(mock_root):
    ztx = MagicMock()
    ztx.bind.return_value = MagicMock()
    with patch("zrok2.listener.openziti.load", return_value=(ztx, 0)) as load:
        Listener("shr_token", mock_root)
    load.assert_called_once_with(mock_root.ZitiIdentityNamed(mock_root.EnvironmentIdentityName()))
    ztx.bind.assert_called_once_with("shr_token")

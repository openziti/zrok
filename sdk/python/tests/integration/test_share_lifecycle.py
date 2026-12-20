"""Integration tests for share creation, listing, detail, and deletion."""

import pytest

from zrok2.share import CreateShare, DefaultNameSelection, DeleteShare, GetShareDetail
from zrok2.listing import list_shares
from zrok2.name import list_namespaces
import zrok2.model as model


class TestShareLifecycle:
    def test_create_and_delete_private_share(self, enabled_root):
        """Create a private tcpTunnel share, verify it appears in listing, then delete."""
        req = model.ShareRequest(
            BackendMode=model.TCP_TUNNEL_BACKEND_MODE,
            ShareMode=model.PRIVATE_SHARE_MODE,
            Target="tcp://localhost:9999",
        )

        share = CreateShare(enabled_root, req)
        assert share.Token != ""

        try:
            # Verify it shows up in list_shares
            shares = list_shares(enabled_root)
            tokens = [s.Token for s in shares]
            assert share.Token in tokens

            # Get detail
            detail = GetShareDetail(enabled_root, share.Token)
            assert detail.Token == share.Token
            assert detail.BackendMode == model.TCP_TUNNEL_BACKEND_MODE
            assert detail.ShareMode == model.PRIVATE_SHARE_MODE
        finally:
            DeleteShare(enabled_root, share)

        # Verify it's gone from listing
        shares_after = list_shares(enabled_root)
        tokens_after = [s.Token for s in shares_after]
        assert share.Token not in tokens_after

    def test_create_and_delete_public_share(self, enabled_root):
        """Create a public share in the default namespace, check the endpoint the controller returns and the target
        it recorded, then delete it and verify it is gone."""
        # the default's namespace alone: the endpoint asserted below is the share's allocated name, not a configured one
        namespace = DefaultNameSelection(enabled_root).NamespaceToken
        namespaces = {ns.NamespaceToken: ns for ns in list_namespaces(enabled_root)}
        assert namespace in namespaces, f"namespace '{namespace}' is not available to the test account"

        target = "http://127.0.0.1:9/"
        req = model.ShareRequest(
            BackendMode=model.PROXY_BACKEND_MODE,
            ShareMode=model.PUBLIC_SHARE_MODE,
            Target=target,
            NameSelections=[model.NameSelection(NamespaceToken=namespace)],
        )

        share = CreateShare(enabled_root, req)
        assert share.Token != ""

        try:
            # zrok v2 returns the endpoint as a bare host name: the share's allocated name in the namespace
            assert share.FrontendEndpoints == [f"{share.Token}.{namespaces[namespace].Name}"]

            detail = GetShareDetail(enabled_root, share.Token)
            assert detail.ShareMode == model.PUBLIC_SHARE_MODE
            assert detail.Target == target
            assert detail.FrontendEndpoints == share.FrontendEndpoints
        finally:
            DeleteShare(enabled_root, share)

        assert share.Token not in [s.Token for s in list_shares(enabled_root)]

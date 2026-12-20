from zrok_api.api import ShareApi, MetadataApi
from zrok2.environment.root import Root
from zrok_api.models.auth_user import AuthUser
from zrok_api.models.share_request import ShareRequest
from zrok_api.models.name_selection import NameSelection as ApiNameSelection
from zrok_api.models.unshare_request import UnshareRequest
from zrok_api.models.update_share_request import UpdateShareRequest
import json
from zrok_api.exceptions import ApiException
import zrok2.model as model


def DefaultNameSelection(root: Root) -> model.NameSelection:
    """The name selection a public share uses when it is given none, as the zrok2 CLI chooses it: the parsed
    Root.DefaultNamespace(). An environment that still configures the zrok v1 default_frontend, and no v2 default, is
    refused rather than published through 'public', since that frontend may not be what the user meant."""
    namespace, frm = root.DefaultNamespace()
    legacy = root.cfg.DefaultFrontend if root.cfg is not None else ""
    if legacy and frm == "binary":
        raise ValueError(f"the environment's configuration sets the zrok v1 default_frontend '{legacy}', which zrok v2 "
                         "does not use, and no zrok v2 default namespace; set one with "
                         "'zrok2 config set defaultNamespace <namespace token>' or ZROK2_DEFAULT_NAMESPACE, or select "
                         "namespaces explicitly, for example [NameSelection(NamespaceToken='public')]")
    return model.ParseNameSelection(namespace)


class Share():
    root: Root
    request: model.ShareRequest
    share: model.Share

    def __init__(self, root: Root, request: model.ShareRequest):
        self.root = root
        self.request = request

    def __enter__(self) -> model.Share:
        self.share = CreateShare(root=self.root, request=self.request)
        return self.share

    def __exit__(self, exception_type, exception_value, exception_traceback):
        if not self.request.Reserved:
            DeleteShare(root=self.root, shr=self.share)


def CreateShare(root: Root, request: model.ShareRequest) -> model.Share:
    """Creates the share the request describes, sending its name selections as given, as the Go SDK does. A public
    request without NameSelections creates a share with no frontend endpoint; DefaultNameSelection(root) is the
    selection the zrok2 CLI would use."""
    if not root.IsEnabled():
        raise Exception("environment is not enabled; enable with 'zrok enable' first!")

    match request.ShareMode:
        case model.PRIVATE_SHARE_MODE:
            out = __newPrivateShare(root, request)
        case model.PUBLIC_SHARE_MODE:
            out = __newPublicShare(root, request)
        case _:
            raise Exception("unknown share mode " + request.ShareMode)
    if len(request.BasicAuth) > 0:
        out.auth_scheme = model.AUTH_SCHEME_BASIC
        out.basic_auth_users = []
        for position, entry in enumerate(request.BasicAuth, start=1):
            # split at the first colon; a password may contain one. the error never quotes the entry.
            username, colon, password = entry.partition(":")
            if not colon:
                raise Exception(
                    f"invalid basic authentication entry at position '{position}': expected <username:password>")
            out.basic_auth_users.append(AuthUser(username=username.strip(), password=password.strip()))

    if request.OauthProvider != "":
        out.auth_scheme = model.AUTH_SCHEME_OAUTH

    try:
        zrok = root.Client()
    except Exception as e:
        raise Exception("error getting zrok client", e)

    try:
        # Use share_with_http_info to get access to the HTTP info and handle custom response format
        share_api = ShareApi(zrok)
        # Add Accept header to handle the custom content type
        custom_headers = {
            'Accept': 'application/json, application/zrok.v1+json'
        }

        response_data = share_api.share_with_http_info(
            body=out,
            _headers=custom_headers
        )

        # Parse response
        if hasattr(response_data, 'data') and response_data.data is not None:
            res = response_data.data
        else:
            raise Exception("invalid response from server")

    except ApiException as e:
        # If it's a content type error, try to parse the raw JSON
        if "Unsupported content type: application/zrok.v1+json" in str(e) and hasattr(e, 'body'):
            try:
                # Parse the response body directly
                res_dict = json.loads(e.body)
                # Create a response object with the expected fields

                class ShareResponse:
                    def __init__(self, share_token, frontend_proxy_endpoints):
                        self.share_token = share_token
                        self.frontend_proxy_endpoints = frontend_proxy_endpoints

                res = ShareResponse(
                    share_token=res_dict.get('shareToken', ''),
                    frontend_proxy_endpoints=res_dict.get('frontendProxyEndpoints', [])
                )
            except (json.JSONDecodeError, ValueError, AttributeError) as json_err:
                raise Exception(f"unable to parse API response: {str(json_err)}") from e
        else:
            raise Exception("unable to create share", e)
    except Exception as e:
        raise Exception("unable to create share", e)

    # the controller answers null, not [], when a share has no frontend endpoint
    return model.Share(Token=res.share_token,
                       FrontendEndpoints=list(res.frontend_proxy_endpoints or []))


def __newPrivateShare(root: Root, request: model.ShareRequest) -> ShareRequest:
    name_selections = None
    if request.NameSelections:
        name_selections = [
            ApiNameSelection(
                namespace_token=ns.NamespaceToken,
                name=ns.Name,
            )
            for ns in request.NameSelections
        ]

    return ShareRequest(env_zid=root.env.ZitiIdentity,
                        share_mode=request.ShareMode,
                        backend_mode=request.BackendMode,
                        target=request.Target,
                        auth_scheme=model.AUTH_SCHEME_NONE,
                        permission_mode=request.PermissionMode,
                        access_grants=request.AccessGrants,
                        name_selections=name_selections,
                        )


def __newPublicShare(root: Root, request: model.ShareRequest) -> ShareRequest:
    # v1 selected frontends; v2 selects namespaces, and its request has no field for frontends. a frontend name is
    # not a namespace token, so it is refused rather than dropped or reinterpreted: dropped, the share would be
    # created without a frontend endpoint.
    if request.Frontends:
        raise ValueError("ShareRequest.Frontends is not supported by zrok v2; select a namespace with "
                         "NameSelections, for example [NameSelection(NamespaceToken='public')]")
    # the v2 request has no unique name either; dropped, the share would get a generated name instead
    if request.UniqueName:
        raise ValueError("ShareRequest.UniqueName is not supported for a public share by zrok v2; to reach the "
                         "share at a name you have created (zrok2 create name), select it: "
                         "NameSelections=[NameSelection(NamespaceToken='<namespace>', Name='<name>')]")

    name_selections = None
    if request.NameSelections:
        name_selections = [
            ApiNameSelection(
                namespace_token=ns.NamespaceToken,
                name=ns.Name,
            )
            for ns in request.NameSelections
        ]

    ret = ShareRequest(env_zid=root.env.ZitiIdentity,
                       share_mode=request.ShareMode,
                       backend_mode=request.BackendMode,
                       target=request.Target,
                       auth_scheme=model.AUTH_SCHEME_NONE,
                       oauth_email_domains=request.OauthEmailAddressPatterns,
                       permission_mode=request.PermissionMode,
                       access_grants=request.AccessGrants,
                       name_selections=name_selections,
                       )
    if request.OauthProvider != "":
        ret.oauth_provider = request.OauthProvider
    if request.OauthAuthorizationCheckInterval != "":
        ret.oauth_refresh_interval = request.OauthAuthorizationCheckInterval

    return ret


def DeleteShare(root: Root, shr: model.Share):
    req = UnshareRequest(env_zid=root.env.ZitiIdentity,
                         share_token=shr.Token)

    try:
        zrok = root.Client()
    except Exception as e:
        raise Exception("error getting zrok client", e)

    try:
        # Add Accept header to handle the custom content type
        share_api = ShareApi(zrok)
        custom_headers = {
            'Accept': 'application/json, application/zrok.v1+json'
        }

        # Use unshare_with_http_info to get access to the HTTP info
        share_api.unshare_with_http_info(
            body=req,
            _headers=custom_headers
        )
    except ApiException as e:
        # If it's a content type error but the operation was likely successful, don't propagate the error
        if "Unsupported content type: application/zrok.v1+json" in str(e) and (200 <= e.status <= 299):
            # The operation was likely successful despite the content type error
            pass
        else:
            raise Exception("error deleting share", e)
    except Exception as e:
        raise Exception("error deleting share", e)


def ReleaseReservedShare(root: Root, shr: model.Share):
    req = UnshareRequest(env_zid=root.env.ZitiIdentity,
                         share_token=shr.Token,
                         reserved=True)

    try:
        zrok = root.Client()
    except Exception as e:
        raise Exception("error getting zrok client", e)

    try:
        # Add Accept header to handle the custom content type
        share_api = ShareApi(zrok)
        custom_headers = {
            'Accept': 'application/json, application/zrok.v1+json'
        }

        # Use unshare_with_http_info to get access to the HTTP info
        share_api.unshare_with_http_info(
            body=req,
            _headers=custom_headers
        )
    except ApiException as e:
        # If it's a content type error but the operation was likely successful, don't propagate the error
        if "Unsupported content type: application/zrok.v1+json" in str(e) and (200 <= e.status <= 299):
            # The operation was likely successful despite the content type error
            pass
        else:
            raise Exception("error releasing share", e)
    except Exception as e:
        raise Exception("error releasing share", e)


def ModifyShare(root: Root, share_token: str, add_access_grants: list[str] = None,
                remove_access_grants: list[str] = None):
    """Update share properties after creation.

    Args:
        root: The Root environment context.
        share_token: The share token to modify.
        add_access_grants: Access grants to add.
        remove_access_grants: Access grants to remove.
    """
    if not root.IsEnabled():
        raise Exception("environment is not enabled; enable with 'zrok enable' first!")

    req = UpdateShareRequest(
        share_token=share_token,
        add_access_grants=add_access_grants or [],
        remove_access_grants=remove_access_grants or [],
    )

    try:
        zrok = root.Client()
    except Exception as e:
        raise Exception("error getting zrok client", e)

    try:
        share_api = ShareApi(zrok)
        custom_headers = {
            'Accept': 'application/json, application/zrok.v1+json'
        }
        share_api.update_share_with_http_info(body=req, _headers=custom_headers)
    except ApiException as e:
        if "Unsupported content type: application/zrok.v1+json" in str(e) and (200 <= e.status <= 299):
            pass
        else:
            raise Exception("error modifying share", e)
    except Exception as e:
        raise Exception("error modifying share", e)


def GetShareDetail(root: Root, share_token: str) -> model.ShareDetail:
    """Get detailed metadata for a single share.

    Args:
        root: The Root environment context.
        share_token: The share token to look up.

    Returns:
        A ShareDetail with the share's metadata.
    """
    if not root.IsEnabled():
        raise Exception("environment is not enabled; enable with 'zrok enable' first!")

    try:
        zrok = root.Client()
    except Exception as e:
        raise Exception("error getting zrok client", e)

    try:
        metadata_api = MetadataApi(zrok)
        res = metadata_api.get_share_detail(share_token=share_token)
    except Exception as e:
        raise Exception("error getting share detail", e)

    return model.ShareDetail(
        Token=res.share_token or "",
        ZId=res.z_id or "",
        EnvZId=res.env_zid or "",
        ShareMode=res.share_mode or "",
        BackendMode=res.backend_mode or "",
        FrontendEndpoints=res.frontend_endpoints or [],
        Target=res.target or "",
        Limited=res.limited or False,
        CreatedAt=res.created_at or 0,
        UpdatedAt=res.updated_at or 0,
    )

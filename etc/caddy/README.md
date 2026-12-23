
# Caddyfile Samples

The Caddyfile samples in this directory are for use with `--backend-mode caddy ./my.Caddyfile` which runs an embedded Caddy server.

The Caddyfile must have this structure because it is rendered as a Go template by zrok to bind the HTTP listener.

```console
http:// {
    bind {{ .ZrokBindAddress }}
    # customize reverse_proxy, file_server, etc.
}
```

## Notes

multiple_upstream.Caddyfile is bundled in the zrok2-agent package for Linux as an example Caddyfile.

## Authentication portals

authentication_portal.Caddyfile signs visitors in before they reach your service, with the `authentication portal` and `authorization policy` of caddy-security. The notes below also apply to a Caddyfile of your own that uses them.

### State the scheme

The portal and the policy do not believe the forwarding headers that arrive at a share, so without help they write `http://` addresses. If visitors reach the share only over HTTPS, put the directives of the `zrok_https` snippet before every `authenticate with` and every `authorize with`. Every redirect, provider callback and form then stays on HTTPS, and nothing has to answer on port 80. Two things to get right:

- Cover both places. If only the portal has them, the policy still sends visitors back through an `http://` address.
- Put them inside a `route` block. Elsewhere Caddy runs `request_header` after `authorize with`, and the policy then believes the host and scheme that a visitor claims.

Do not use them for a share that visitors open over plain HTTP, such as `zrok2 access private` on a local address.

### Tell visitors apart

After five wrong passwords, the portal refuses password sign-in from that visitor for five minutes. It cannot see who is visiting a share, so by default it refuses everyone. The directives of the `zrok_visitor_address` snippet give it the visitor's address from `X-Forwarded-For`. An IPv4 visitor then shares the limit with their /24 network. Visitors who are already signed in are not affected either way.

Only an address written by something you trust is worth using, so the snippet must match what stands in front of the zrok frontend:

| In front of the frontend | Use |
|---|---|
| Nothing: visitors connect to the frontend itself | The snippet as it is. |
| One load balancer that appends to `X-Forwarded-For`, and nothing else can connect to the frontend | Both patterns with `\s*,\s*[^,\s]+` inserted before the final `$`. |
| You do not know | The snippet as it is. At worst all visitors count as one again. |

Do not use the load balancer form without a load balancer: visitors could then choose their own address. Someone who can reach the share with `zrok2 access private` runs the frontend themselves and can claim any address, so there the limit does not stop them from guessing; use strong passwords.

`validate source address` in a policy compares the same address. On a share it needs `zrok_visitor_address` before both the portal and the policy. Without it, a session ends whenever the frontend opens another connection to the share.

### Upgrading from zrok v2.0.12 or earlier

- **Scheme and address:** add the directives described above.
- **Session cookie:** it is now named `AUTHP_ACCESS_TOKEN` instead of `access_token`. If something else reads `access_token`, use the new name. Add this line beside the `zrok_https` directives in both places, or a visitor who was signed in before the upgrade may be unable to sign in again until they close the browser. Everyone signs in once more after the upgrade.

  ```console
  request_header Cookie "(^|; ?)access_token=[^;]*" "$1"
  ```

- **Landing page:** a visitor lands on the portal's page after signing in, unless the portal has a `trust login redirect uri` rule for the share, as in the sample. In the sample's `trust login redirect uri` rule, use the host visitors see in their browser. If they use an HTTPS port other than 443, include it, for example `share.example.com:8443`. Leave out the scheme and path.

If visitors sign in through a `saml identity provider`, check these at the same time:

- **Sign-in link:** the share's SAML sign-in link now sends an authentication request to the identity provider. If the provider's application allows only identity-provider-initiated sign-in, enable service-provider-initiated sign-in as well.
- **Application tiles:** sign-in has to start at the share. A response that the share did not ask for is refused, so a tile in the provider's dashboard fails until its start or sign-on URL is `https://<share>/auth/saml/<realm>`. Visitors must accept cookies from the share and finish within five minutes.
- **`acs_url`:** it has to be exactly the `https://` address that visitors use.
- **Signing certificate:** only the certificate in `idp_sign_cert_location` is trusted, even if the provider's metadata lists others. When the provider changes its certificate, replace that file and restart the share.
- **Audience:** the provider has to send an audience, and it has to equal `entity_id`. An assertion without one used to be accepted.
- **Subject:** a name identifier with the `transient` format is refused. Send a persistent identifier or an email address.
- **Signature:** a signature must contain exactly one reference, which is what SAML requires and providers normally send.

// Package browser is the small browser and HTTPS support that the end-to-end scenarios share: a headless Chromium
// driven over the DevTools pipe, with a fresh profile and a disposable home whose certificate store trusts one
// in-memory authority and nothing else of the test's; that authority; and a test-only HTTPS front, a TLS reverse
// proxy on loopback that presents the authority's certificate for each host it is given and forwards to a plain
// HTTP upstream, keeping the request's host.
//
// the browser reaches only the hosts it is given, each at loopback; every other name is unresolvable, so nothing it
// does depends on, or reaches, the network. its certificate verification is the browser's own: the authority is a
// trust anchor in the home's NSS database, not an exception, so a certificate that does not name the host is still
// refused.
//
// it is test support, imported only by tests. launching the browser needs a Chromium and NSS's certutil; the
// authority and the front need neither.
package browser

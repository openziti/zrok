// Package oidcscenario holds the end-to-end frontend OIDC scenario that the Linux integration job runs against its
// kept instance, through dangerous.linux.bash: sign-in, a declined sign-in and sign-out, as a browser goes through
// them, against a local OpenID Connect provider for synthetic identities, through both of zrok's frontend
// implementations, each run from the candidate's installed zrok2 beside the instance's own frontend.
//
// the scenario skips without its configuration, so 'go test ./...' passes without an instance; the workflow step
// fails on a skip. the package's other tests check, without an instance, the provider's contract with the OIDC
// library the frontends use, the configurations the scenario gives its frontends, how it runs and stops them, and
// what it withholds from its output.
package oidcscenario

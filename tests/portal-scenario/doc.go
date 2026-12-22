// Package portalscenario holds the end-to-end authentication portal scenario that the Linux integration job runs
// against its kept instance, through dangerous.linux.bash: a share owner's caddy-security portal, working on the
// zrok v2.0.12 release binary, is migrated by the steps in etc/caddy/README.md and run on the candidate's installed
// zrok2 under the same reserved name, and a real headless Chromium signs in to it over HTTPS by password, OpenID
// Connect and SAML, through the instance's frontend and the OpenZiti network.
//
// the scenario skips without its configuration, so 'go test ./...' passes without an instance; the workflow step
// fails on a skip. TestMigrationFollowsTheGuidance, which holds the migrated configuration to the published guidance,
// runs everywhere.
package portalscenario

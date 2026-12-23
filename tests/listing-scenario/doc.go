// Package listingscenario holds the end-to-end directory listing scenario that the Linux integration job runs against
// its kept instance, through dangerous.linux.bash: a real headless Chromium, over HTTPS, browses the default listing
// of a 'zrok2 share public --backend-mode web' share and of a '--backend-mode caddy' share whose Caddyfile uses
// 'file_server browse', each run from the candidate's installed zrok2 and reached through the instance's frontend and
// the OpenZiti network.
//
// the scenario skips without its configuration, so 'go test ./...' passes without an instance; the workflow step
// fails on a skip. the local rehearsal runs the same checks against a listing Caddy serves in the test, and runs only
// when a browser and certutil are named to it.
package listingscenario

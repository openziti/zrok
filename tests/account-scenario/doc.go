// Package accountscenario holds the end-to-end account and mail scenario that the Linux integration job runs
// against its kept controller, through dangerous.linux.bash: registration and password reset through the links the
// controller mails, and a bandwidth warning raised by real traffic through the metrics and limits pipeline.
//
// the scenario skips without its configuration, so 'go test ./...' passes without a controller; the workflow step
// fails on a skip.
package accountscenario

// Package integrationworkflow holds the regression tests for the required integration run in
// .github/workflows/integration-tests.yml: the test steps' handling of configuration, credentials and structured
// results (check-results.py), and the Python SDK examples harness (sdk/python/examples/test-examples.bash).
//
// the tests run the workflow's own step scripts and the harness itself against local fixtures in testdata: fake
// pytest, go and sudo commands, recorded go test -json streams, fake examples served on loopback, and stub SDK
// modules. they contact no controller, no network beyond loopback, and nothing outside their temporary directories.
// they build only on linux, where the workflow runs; this file keeps the package present on every platform.
package integrationworkflow

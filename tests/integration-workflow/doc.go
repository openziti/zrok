// Package integrationworkflow holds the regression tests for the required integration run in
// .github/workflows/integration-tests.yml: the test steps' handling of configuration, credentials and structured
// results (check-results.py), the Python SDK examples harness (sdk/python/examples/test-examples.bash), the Node SDK
// packed consumer harness (tests/node-sdk-scenario/packed-consumer.bash), and the credential handling of the
// deployment scripts the jobs run (docker/compose/zrok2-instance/dangerous.docker.test.bash with compose.canary.yml,
// and nfpm/dangerous.linux.test.bash) and of the steps that dump their diagnostics.
//
// the tests run the workflow's own step scripts, the harness and the deployment scripts themselves against local
// fixtures in testdata: fake pytest, go and sudo commands, recorded go test -json streams, fake examples served on
// loopback, stub SDK modules, and fakes for every command a deployment script would run against the host, which
// print synthetic credentials wherever a script claims to protect the output. a deployment script runs on a PATH of
// those fakes and a list of approved ordinary utilities alone, checked before it starts, so that a host command
// without a fake does not resolve. they contact no controller, no network beyond loopback, and nothing outside their
// temporary directories. they build only on linux, where the workflow runs; this file keeps the package present on
// every platform.
package integrationworkflow

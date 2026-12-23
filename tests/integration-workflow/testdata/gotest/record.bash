#!/usr/bin/env bash
# records real go test -json streams from ./module for the checker's tests: <mode>.jsonl and <mode>.status.
# usage: record.bash [output-dir], with the go toolchain the workflow uses; the endpoint and token are synthetic.
set -o errexit -o nounset -o pipefail
out="$(mkdir -p "${1:-.}" && cd "${1:-.}" && pwd)"
cd "$(dirname "${BASH_SOURCE[0]}")"
token='SYNTHETIC+admin/token=Qx7wz9'
record() {
    local mode="$1"; shift
    local status=0
    (cd module && env "$@" go test ./... -run Integration -count=1 -json -trimpath ${GOTEST_EXTRA:-}) > "${out}/${mode}.jsonl" || status=$?
    echo "${status}" > "${out}/${mode}.status"
}
record skip-all ZROK2_API_ENDPOINT= ZROK2_ADMIN_TOKEN=
for mode in pass skip-one fail panic; do
    record "${mode}" ZROK2_API_ENDPOINT=http://controller.invalid ZROK2_ADMIN_TOKEN="${token}" FIXTURE_MODE="${mode}"
done
GOTEST_EXTRA="-timeout 2s" record timeout ZROK2_API_ENDPOINT=http://controller.invalid ZROK2_ADMIN_TOKEN="${token}" FIXTURE_MODE=timeout
GOTEST_EXTRA="-tags fixturebroken" record build-fail ZROK2_API_ENDPOINT=http://controller.invalid ZROK2_ADMIN_TOKEN="${token}" FIXTURE_MODE=pass
(cd module && go test ./other/... ./nofiles/... -run Integration -count=1 -json -trimpath) > "${out}/none.jsonl" || true
echo 0 > "${out}/none.status"

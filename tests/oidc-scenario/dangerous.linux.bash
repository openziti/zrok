#!/usr/bin/env bash

# Run the frontend OIDC scenario against the instance that nfpm/dangerous.linux.test.bash --keep left running.
#
# TestFrontendOIDCScenario (tests/oidc-scenario) runs a local OpenID Connect provider for synthetic identities and,
# from the candidate's installed zrok2, a 'zrok2 access public' and a 'zrok2 access dynamicProxy' of its own, each on
# loopback ports with that provider in its configuration. Through each it signs a browser in to a public share of a
# synthetic account, declines a sign-in with a second browser, and signs the first out. The instance's frontend,
# controller and their configurations are left as they are.
#
# This script gives the scenario what it takes from the instance, read with sudo: the controller's admin secret, to
# create the synthetic account; the deployed frontend configuration, whose frontend token, AMQP subscription and
# controller service the scenario's dynamicProxy reuses; and a copy of the frontend's Ziti identity, which both of the
# scenario's frontends use, as the instance's frontend does. The scenario's go test -json results pass through
# check-results.py, which fails on no test, any skip, any failure or an incomplete result.
#
# Usage:
#   dangerous.linux.bash --disposable-instance     run the scenario; nothing is read without the flag
#
# Environment: ZROK2_API_ENDPOINT (the instance's), RESULTS (the results file), and on a runner GITHUB_ACTIONS and
# GITHUB_STEP_SUMMARY.
#
# Credentials: the admin secret is registered for masking on a runner before anything uses it, and redacted from the
# results. The copies of the frontend's configuration and identity, which hold credentials of the instance, are
# made into a private temporary directory and never printed. The scenario's frontends are given those copies and
# none of the step's environment. The scenario's report, its redacted record of each step, is shown passed or failed.
#
# Clean up: the temporary directory, and the copies in it, are removed on exit, passed or failed. The scenario stops
# its provider and frontends, and releases its environment and shares. The synthetic account is retained, as the
# inventory's 'scenario' class.

set -o errexit
set -o nounset
set -o pipefail

ZROK2_ETC=/etc/zrok2
FRONTEND_HOME=/var/lib/zrok2-frontend
ZROK2_BIN=/usr/bin/zrok2
IDENTITY=public
NAMESPACE=public

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "${here}/../.." && pwd)"

log() { printf 'oidc scenario: %s\n' "$*"; }

_secrets=()

# show <redacted text...>: prints third-party lines prefixed, so that none acts as a workflow command, with every
# carriage return a line break and every known credential replaced
show() {
    local _line _secret
    tr '\r' '\n' | while IFS= read -r _line || [[ -n "${_line}" ]]; do
        for _secret in "${_secrets[@]}"; do
            _line="${_line//"${_secret}"/***}"
        done
        _line="${_line//"##["/"##[\\"}"
        printf '    | %s\n' "${_line}"
    done
}

# register_secret: remembers a credential, and on a runner masks it before anything uses it
register_secret() {
    _secrets+=("$1")
    if [[ "${GITHUB_ACTIONS:-}" == "true" ]]; then
        printf '::add-mask::%s\n' "$1"
    fi
}

case "${1:-}" in
    --disposable-instance)
        ;;
    *)
        echo "usage: dangerous.linux.bash --disposable-instance" >&2
        echo "this reads the zrok2 instance's admin secret and its frontend's identity on this host; run it only against a disposable instance" >&2
        exit 2 ;;
esac

: "${ZROK2_API_ENDPOINT:?ZROK2_API_ENDPOINT must name the controller of the instance}"
RESULTS="${RESULTS:-${RUNNER_TEMP:-/tmp}/oidc-scenario.json}"

workdir="$(mktemp -d "${RUNNER_TEMP:-/tmp}/oidc-scenario.XXXXXX")"
cleanup() {
    local _status=$?
    rm -rf "${workdir}"
    exit "${_status}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# the copies are the test user's alone
umask 077

# the admin secret is the first entry under admin.secrets, read as the Go SDK step reads it
admin_token="$(sudo cat "${ZROK2_ETC}/ctrl.yml" 2>/dev/null | awk '
    /^[^[:space:]#]/ { admin = ($0 ~ /^admin:[[:space:]]*$/); secrets = 0; next }
    admin && /^[[:space:]]+secrets:[[:space:]]*$/ { secrets = 1; next }
    secrets && /^[[:space:]]+-[[:space:]]*[^[:space:]]/ { sub(/^[[:space:]]+-[[:space:]]*/, ""); sub(/[[:space:]]+$/, ""); print; exit }
    secrets && /^[[:space:]]+[^[:space:]-]/ { secrets = 0 }
')" || {
    log "could not read the controller configuration '${ZROK2_ETC}/ctrl.yml'; is the Linux instance kept?"
    exit 1
}
if [[ -z "${admin_token}" ]]; then
    log "the controller configuration '${ZROK2_ETC}/ctrl.yml' names no admin secret"
    exit 1
fi
register_secret "${admin_token}"

if ! sudo cat "${ZROK2_ETC}/frontend.yml" > "${workdir}/frontend.yml" 2>/dev/null; then
    log "could not read the frontend configuration '${ZROK2_ETC}/frontend.yml'"
    exit 1
fi
mkdir -p "${workdir}/home/.zrok2/identities"
if ! sudo cat "${FRONTEND_HOME}/.zrok2/identities/${IDENTITY}.json" > "${workdir}/home/.zrok2/identities/${IDENTITY}.json" 2>/dev/null; then
    log "could not read the frontend's identity '${FRONTEND_HOME}/.zrok2/identities/${IDENTITY}.json'"
    exit 1
fi

export ZROK2_API_ENDPOINT
export ZROK2_ADMIN_TOKEN="${admin_token}"
export ZROK2_OIDC_BINARY="${ZROK2_BIN}"
export ZROK2_OIDC_FRONTEND_CONFIG="${workdir}/frontend.yml"
export ZROK2_OIDC_FRONTEND_HOME="${workdir}/home"
export ZROK2_OIDC_NAMESPACE="${NAMESPACE}"
export ZROK2_OIDC_REPORT="${workdir}/report.txt"

cd "${repo}"
status=0
go test ./tests/oidc-scenario/ -run '^TestFrontendOIDCScenario$' -count=1 -timeout 8m -json > "${RESULTS}" || status=$?
checked=0
python3 tests/integration-workflow/check-results.py --format gotest --exit-status "${status}" \
    --summary "${GITHUB_STEP_SUMMARY:-/dev/null}" --redact-env ZROK2_ADMIN_TOKEN "${RESULTS}" || checked=$?
if [[ -s "${ZROK2_OIDC_REPORT}" ]]; then
    log "what the scenario observed:"
    show < "${ZROK2_OIDC_REPORT}"
fi
if (( checked )); then
    log "FAILED"
    exit 1
fi
log "PASSED"

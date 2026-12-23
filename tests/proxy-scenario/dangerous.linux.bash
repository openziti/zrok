#!/usr/bin/env bash

# Run the proxy and telemetry scenario against the instance that nfpm/dangerous.linux.test.bash --keep left running.
#
# TestProxyScenario (tests/proxy-scenario) enables an environment for a synthetic account with the candidate's
# installed zrok2 and shares a synthetic HTTP service on loopback through public Caddyfile shares. It forwards
# ordinary responses, trailers and an event stream over HTTP/1.1 and HTTP/2 through a TLS 'zrok2 access dynamicProxy'
# of its own on loopback, signed by a disposable authority; it exports traces and Caddy's request metrics over TLS to a
# collector on loopback; and it releases shares with a final trace still queued, through 'zrok2 share public
# --force-local' and through a zrok2 agent of its own, once with the collector healthy and once with it refusing every
# export for longer than the agent allows a worker to stop. The instance's frontend, controller and their
# configurations are left as they are.
#
# This script gives the scenario what it takes from the instance, read with sudo: the controller's admin secret, to
# create the synthetic account; the deployed frontend configuration, whose frontend token, AMQP subscription and
# controller service the scenario's dynamicProxy reuses; and a copy of the frontend's Ziti identity, which the
# scenario's dynamicProxy uses, as the instance's frontend does. The scenario's go test -json results pass through
# check-results.py, which fails on no test, any skip, any failure or an incomplete result.
#
# Usage:
#   dangerous.linux.bash --disposable-instance     run the scenario; nothing is read without the flag
#
# Environment: ZROK2_API_ENDPOINT (the instance's), ZROK2_FRONTEND_PORT (its frontend's, on this host), RESULTS (the
# results file), and on a runner GITHUB_ACTIONS and GITHUB_STEP_SUMMARY.
#
# Credentials: the admin secret is registered for masking on a runner before anything uses it, and redacted from the
# results. The copies of the frontend's configuration and identity, which hold credentials of the instance, are
# made into a private temporary directory and never printed. The scenario's zrok2 processes are given none of the
# step's environment. The scenario's report, its redacted record of each check, is shown passed or failed.
#
# Clean up: the temporary directory, and the copies in it, are removed on exit, passed or failed. The scenario stops
# its frontend, agent and share processes, releases its shares and disables its environment. The synthetic account is
# retained, as the inventory's 'scenario' class.

set -o errexit
set -o nounset
set -o pipefail

ZROK2_ETC=/etc/zrok2
FRONTEND_HOME=/var/lib/zrok2-frontend
ZROK2_BIN=/usr/bin/zrok2
IDENTITY=public

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "${here}/../.." && pwd)"

log() { printf 'proxy scenario: %s\n' "$*"; }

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
: "${ZROK2_FRONTEND_PORT:?ZROK2_FRONTEND_PORT must name the port of the instance frontend on this host}"
RESULTS="${RESULTS:-${RUNNER_TEMP:-/tmp}/proxy-scenario.json}"

workdir="$(mktemp -d "${RUNNER_TEMP:-/tmp}/proxy-scenario.XXXXXX")"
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
export ZROK2_PROXY_BINARY="${ZROK2_BIN}"
export ZROK2_PROXY_FRONTEND="127.0.0.1:${ZROK2_FRONTEND_PORT}"
export ZROK2_PROXY_FRONTEND_CONFIG="${workdir}/frontend.yml"
export ZROK2_PROXY_FRONTEND_HOME="${workdir}/home"
export ZROK2_PROXY_REPORT="${workdir}/report.txt"

cd "${repo}"
status=0
go test ./tests/proxy-scenario/ -run '^TestProxyScenario$' -count=1 -timeout 10m -json > "${RESULTS}" || status=$?
checked=0
python3 tests/integration-workflow/check-results.py --format gotest --exit-status "${status}" \
    --summary "${GITHUB_STEP_SUMMARY:-/dev/null}" --redact-env ZROK2_ADMIN_TOKEN "${RESULTS}" || checked=$?
if [[ -s "${ZROK2_PROXY_REPORT}" ]]; then
    log "what the scenario observed:"
    show < "${ZROK2_PROXY_REPORT}"
fi
if (( checked )); then
    log "FAILED"
    exit 1
fi
log "PASSED"

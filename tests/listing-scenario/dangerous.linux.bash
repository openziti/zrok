#!/usr/bin/env bash

# Run the directory listing scenario against the instance that nfpm/dangerous.linux.test.bash --keep left running.
#
# TestDirectoryListingScenario (tests/listing-scenario) enables an environment for a synthetic account with the
# candidate's installed zrok2, runs a 'zrok2 share public --backend-mode web' share and a '--backend-mode caddy' share
# whose Caddyfile uses 'file_server browse', and browses both default listings in a headless Chromium over HTTPS:
# through a test-only TLS front on loopback, the instance's frontend and the OpenZiti network. The instance's
# frontend, controller and their configurations are left as they are.
#
# This script gives the scenario what it takes from the host: the controller's admin secret, read with sudo, to create
# the synthetic account; the browser, Google Chrome or else Chromium; and NSS's certutil, with which the scenario makes
# its test authority a trust anchor in the browser's disposable home. A missing secret, browser or certutil fails the
# step before the scenario runs. The scenario's go test -json results pass through check-results.py, which fails on
# no test, any skip, any failure or an incomplete result.
#
# Usage:
#   dangerous.linux.bash --disposable-instance     run the scenario; nothing is read without the flag
#
# Environment: ZROK2_API_ENDPOINT (the instance's), ZROK2_FRONTEND_PORT (its frontend's, on this host), RESULTS (the
# results file), and on a runner GITHUB_ACTIONS and GITHUB_STEP_SUMMARY.
#
# Credentials: the admin secret is registered for masking on a runner before anything uses it, and redacted from the
# results. The scenario's zrok2, browser and certutil are given none of the step's environment. The scenario's
# report, its redacted record of each check, is shown passed or failed.
#
# Clean up: the temporary directory is removed on exit, passed or failed. The scenario stops the browser and every
# process of its group, its front and its share workers, and requires the controller to list neither its shares nor,
# once disabled, its environment. The synthetic account is retained, as the inventory's 'scenario' class.

set -o errexit
set -o nounset
set -o pipefail

ZROK2_ETC=/etc/zrok2
ZROK2_BIN=/usr/bin/zrok2
BROWSERS=(google-chrome chromium)

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "${here}/../.." && pwd)"

log() { printf 'listing scenario: %s\n' "$*"; }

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
        echo "this reads the zrok2 instance's admin secret on this host and creates an account on it; run it only against a disposable instance" >&2
        exit 2 ;;
esac

# no apostrophe in these messages: inside a double-quoted expansion it would open a quoted string
: "${ZROK2_API_ENDPOINT:?ZROK2_API_ENDPOINT must name the controller of the instance}"
: "${ZROK2_FRONTEND_PORT:?ZROK2_FRONTEND_PORT must name the port of the frontend of the instance on this host}"
RESULTS="${RESULTS:-${RUNNER_TEMP:-/tmp}/listing-scenario.json}"

browser=""
for _candidate in "${BROWSERS[@]}"; do
    if browser="$(command -v "${_candidate}")"; then
        break
    fi
    browser=""
done
if [[ -z "${browser}" ]]; then
    log "no browser: neither 'google-chrome' nor 'chromium' is on the PATH"
    exit 1
fi
if ! certutil="$(command -v certutil)"; then
    log "no certutil, which the browser's trust in the scenario's authority needs; it is in the 'libnss3-tools' package"
    exit 1
fi

workdir="$(mktemp -d "${RUNNER_TEMP:-/tmp}/listing-scenario.XXXXXX")"
cleanup() {
    local _status=$?
    rm -rf "${workdir}"
    exit "${_status}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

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

log "browser '${browser}', certutil '${certutil}'"

export ZROK2_API_ENDPOINT
export ZROK2_ADMIN_TOKEN="${admin_token}"
export ZROK2_LISTING_BINARY="${ZROK2_BIN}"
export ZROK2_LISTING_FRONTEND="127.0.0.1:${ZROK2_FRONTEND_PORT}"
export ZROK2_LISTING_BROWSER="${browser}"
export ZROK2_LISTING_CERTUTIL="${certutil}"
export ZROK2_LISTING_REPORT="${workdir}/report.txt"

cd "${repo}"
status=0
go test ./tests/listing-scenario/ -run '^TestDirectoryListingScenario$' -count=1 -timeout 8m -json > "${RESULTS}" || status=$?
checked=0
python3 tests/integration-workflow/check-results.py --format gotest --exit-status "${status}" \
    --summary "${GITHUB_STEP_SUMMARY:-/dev/null}" --redact-env ZROK2_ADMIN_TOKEN "${RESULTS}" || checked=$?
if [[ -s "${ZROK2_LISTING_REPORT}" ]]; then
    log "what the scenario observed:"
    show < "${ZROK2_LISTING_REPORT}"
fi
if (( checked )); then
    log "FAILED"
    exit 1
fi
log "PASSED"

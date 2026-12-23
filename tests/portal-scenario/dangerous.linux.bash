#!/usr/bin/env bash

# Run the authentication portal scenario against the instance that nfpm/dangerous.linux.test.bash --keep left running.
#
# TestAuthenticationPortalScenario (tests/portal-scenario) takes a share owner through the upgrade from v2.0.12: the
# v2.0.12 release's zrok2 enables an environment for a synthetic account, reserves a name and shares an
# authentication portal Caddyfile on it; a headless Chromium signs in by password, OpenID Connect and SAML over HTTPS,
# through a test-only TLS front on loopback, the instance's frontend and the OpenZiti network. The candidate's
# installed zrok2 then shares the same name, first with the unchanged file, which must not work, then with the file
# after the upgrade steps in etc/caddy/README.md, against which the browser signs in by each method, keeps the
# session, is refused without the permission and signs out. The instance's frontend, controller and their
# configurations are left as they are.
#
# This script gives the scenario what it takes from the host: the controller's admin secret, read with sudo, to create
# the synthetic account; the v2.0.12 release's zrok2 for linux amd64, downloaded from the release and verified against
# the digests pinned below, the archive's also against the release's published checksums; the browser, Google Chrome
# or else Chromium; and NSS's certutil, with which the scenario makes its test authority a trust anchor in the
# browser's disposable home. A missing secret, browser or certutil, or a release file that does not match, fails the
# step before the scenario runs. The scenario's go test -json results pass through check-results.py, which fails on no
# test, any skip, any failure or an incomplete result.
#
# Usage:
#   dangerous.linux.bash --disposable-instance     run the scenario; nothing is read or downloaded without the flag
#
# Environment: ZROK2_API_ENDPOINT (the instance's), ZROK2_FRONTEND_PORT (its frontend's, on this host), RESULTS (the
# results file), and on a runner GITHUB_ACTIONS and GITHUB_STEP_SUMMARY.
#
# Credentials: the admin secret is registered for masking on a runner before anything uses it, and redacted from the
# results. The scenario's zrok2 processes, browser and certutil are given none of the step's environment. The
# scenario's report, its redacted record of each check, is shown passed or failed.
#
# Clean up: the temporary directory, which holds the release's files, is removed on exit, passed or failed. The
# scenario stops the browser and every process of its group, its front, its identity providers and its share workers,
# and requires the controller to list no share; it deletes the reserved name and disables the environment, and
# requires the controller to list neither. The synthetic account is retained, as the inventory's 'scenario' class.

set -o errexit
set -o nounset
set -o pipefail

ZROK2_ETC=/etc/zrok2
ZROK2_BIN=/usr/bin/zrok2
BROWSERS=(google-chrome chromium)

# the v2.0.12 release, linux amd64: the archive's digest as the release publishes it, and the digest of the zrok2 in it
FORMER_RELEASE=https://github.com/openziti/zrok/releases/download/v2.0.12
FORMER_ARCHIVE=zrok_2.0.12_linux_amd64.tar.gz
FORMER_ARCHIVE_SHA256=36ef9f8637ca241d50a9af5055e6625cca66dea58ee4b77863ace6638c8e9302
FORMER_BINARY_SHA256=f3f8935500253d85ae715ced15faa8203f509442b87772201b01641a34a0b47f

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "${here}/../.." && pwd)"

log() { printf 'portal scenario: %s\n' "$*"; }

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

# digest <file>: the file's SHA-256
digest() {
    sha256sum "$1" | cut -d' ' -f1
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
RESULTS="${RESULTS:-${RUNNER_TEMP:-/tmp}/portal-scenario.json}"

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

workdir="$(mktemp -d "${RUNNER_TEMP:-/tmp}/portal-scenario.XXXXXX")"
cleanup() {
    local _status=$?
    rm -rf "${workdir}"
    exit "${_status}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# the release's files are downloaded into a directory of their own and nothing in it runs until it is verified
mkdir "${workdir}/release" "${workdir}/former"
for _file in "${FORMER_ARCHIVE}" checksums.sha256.txt; do
    if ! curl --fail --silent --show-error --location --proto '=https' --tlsv1.2 --retry 3 --max-time 300 \
        --output "${workdir}/release/${_file}" "${FORMER_RELEASE}/${_file}"; then
        log "could not download '${FORMER_RELEASE}/${_file}'"
        exit 1
    fi
done
archive_digest="$(digest "${workdir}/release/${FORMER_ARCHIVE}")"
if [[ "${archive_digest}" != "${FORMER_ARCHIVE_SHA256}" ]]; then
    log "the release archive '${FORMER_ARCHIVE}' has the SHA-256 '${archive_digest}', not the pinned '${FORMER_ARCHIVE_SHA256}'"
    exit 1
fi
if ! grep -Fqx "${FORMER_ARCHIVE_SHA256}  ./${FORMER_ARCHIVE}" "${workdir}/release/checksums.sha256.txt"; then
    log "the release's published checksums do not list '${FORMER_ARCHIVE}' with the pinned SHA-256 '${FORMER_ARCHIVE_SHA256}'"
    exit 1
fi
if ! tar -xzf "${workdir}/release/${FORMER_ARCHIVE}" -C "${workdir}/former" --no-same-owner zrok2; then
    log "the release archive '${FORMER_ARCHIVE}' has no 'zrok2'"
    exit 1
fi
former="${workdir}/former/zrok2"
binary_digest="$(digest "${former}")"
if [[ "${binary_digest}" != "${FORMER_BINARY_SHA256}" ]]; then
    log "the release's zrok2 has the SHA-256 '${binary_digest}', not the pinned '${FORMER_BINARY_SHA256}'"
    exit 1
fi
log "the v2.0.12 release's zrok2: archive SHA-256 '${archive_digest}' as published, zrok2 SHA-256 '${binary_digest}'"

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
export ZROK2_PORTAL_BINARY="${ZROK2_BIN}"
export ZROK2_PORTAL_FORMER_BINARY="${former}"
export ZROK2_PORTAL_FORMER_SHA256="${FORMER_BINARY_SHA256}"
export ZROK2_PORTAL_FRONTEND="127.0.0.1:${ZROK2_FRONTEND_PORT}"
export ZROK2_PORTAL_BROWSER="${browser}"
export ZROK2_PORTAL_CERTUTIL="${certutil}"
export ZROK2_PORTAL_REPORT="${workdir}/report.txt"

cd "${repo}"
status=0
go test ./tests/portal-scenario/ -run '^TestAuthenticationPortalScenario$' -count=1 -timeout 10m -json > "${RESULTS}" || status=$?
checked=0
python3 tests/integration-workflow/check-results.py --format gotest --exit-status "${status}" \
    --summary "${GITHUB_STEP_SUMMARY:-/dev/null}" --redact-env ZROK2_ADMIN_TOKEN "${RESULTS}" || checked=$?
if [[ -s "${ZROK2_PORTAL_REPORT}" ]]; then
    log "what the scenario observed:"
    show < "${ZROK2_PORTAL_REPORT}"
fi
if (( checked )); then
    log "FAILED"
    exit 1
fi
log "PASSED"

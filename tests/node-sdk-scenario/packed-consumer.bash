#!/usr/bin/env bash

# The Node SDK as an application installs it, end to end against a live zrok2 instance: the SDK is built from this
# checkout and packed, the tarball is installed in a clean consumer project outside the SDK tree, and consumer.mjs,
# using the installed package's public API alone, loads and initializes the native OpenZiti binding, shares a unique
# response publicly through express(share), and is fetched through the instance's public frontend and the OpenZiti
# network. The response must be exactly what the consumer was given. On SIGINT the consumer releases the share,
# requires that its environment no longer lists it, and disables the environment; it must then exit 0.
#
# The account is a scenario account, 'scenario-node-sdk-consumer-<random>@zrok.internal', created here with the admin
# token, which never reaches the consumer. The account is retained, as the controller inventory's 'scenario' class;
# the inventory, which runs later, is what shows the share and environment gone from the controller. The account
# token is a credential: on a runner it is registered for masking before anything uses it, and it is removed from any
# log this script shows.
#
# Any failure to build, pack or install, a consumer that is not ready, a missing or malformed endpoint, a wrong or
# missing response, or a consumer that does not release and exit cleanly on request fails the run. Nothing is skipped.
# Every file lives under one temporary directory, removed on exit after the consumer is stopped.
#
# Requires:
#   ZROK2_API_ENDPOINT     controller URL
#   ZROK2_ADMIN_TOKEN      admin secret for account creation
#   ZROK2_FRONTEND_SCHEME  the public frontend's scheme, http or https
#   ZROK2_FRONTEND_PORT    the public frontend's port, reached on the loopback address
#   node and npm           Node.js 22.18 or later, which the SDK build requires
#   curl
#
# Optional, in seconds:
#   ZROK2_CONSUMER_READY_TIMEOUT    the consumer's readiness, and the share's delivery (default 60)
#   ZROK2_CONSUMER_STOP_TIMEOUT     the consumer's exit after SIGINT (default 30)
#   ZROK2_CONSUMER_REQUEST_TIMEOUT  a single request (default 10)
#
# Usage:
#   ZROK2_API_ENDPOINT=http://localhost:18080 ZROK2_ADMIN_TOKEN=<token> ZROK2_FRONTEND_SCHEME=http \
#       ZROK2_FRONTEND_PORT=8080 bash tests/node-sdk-scenario/packed-consumer.bash

set -o errexit
set -o nounset
set -o pipefail

READY_TIMEOUT="${ZROK2_CONSUMER_READY_TIMEOUT:-60}"
STOP_TIMEOUT="${ZROK2_CONSUMER_STOP_TIMEOUT:-30}"
REQUEST_TIMEOUT="${ZROK2_CONSUMER_REQUEST_TIMEOUT:-10}"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
SDK_DIR="${REPO_ROOT}/sdk/nodejs/sdk"

log_info()  { printf 'INFO: %s\n' "$1" >&2; }
log_pass()  { printf 'PASS: %s\n' "$1" >&2; }
log_error() { printf 'ERROR: %s\n' "$1" >&2; }

summary_line() { [[ -z "${GITHUB_STEP_SUMMARY:-}" ]] || printf '%s\n' "$1" >> "${GITHUB_STEP_SUMMARY}"; }

WORK=""
ACCOUNT_TOKEN=""
CONSUMER_PID=""
CONSUMER_STATUS=""

# redact <text>: the text with the admin and account tokens removed
redact() {
    local text="$1"
    [[ -z "${ZROK2_ADMIN_TOKEN:-}" ]] || text="${text//"${ZROK2_ADMIN_TOKEN}"/[redacted]}"
    [[ -z "${ACCOUNT_TOKEN}" ]] || text="${text//"${ACCOUNT_TOKEN}"/[redacted]}"
    printf '%s' "${text}"
}

# show_log <name> <file>: the end of a log for diagnosis, with both tokens removed, control characters replaced with
# '?', and every line prefixed, so no line can act as a workflow command on a runner
show_log() {
    local line
    [[ -f "$2" ]] || return 0
    echo "----- $1 -----" >&2
    while IFS= read -r line || [[ -n "${line}" ]]; do
        line="$(redact "${line}")"
        printf '    | %s\n' "${line//[[:cntrl:]]/?}" >&2
    done < <(tail -n 40 "$2")
}

# sanitize <text>: prints the text with both tokens removed, every character outside a conservative set replaced
# with '?', and at most 120 characters, so a value quoted in a message cannot carry a credential or a control sequence
sanitize() {
    local text
    text="$(redact "$1")"
    text="${text//[^A-Za-z0-9._:\/\[\] -]/?}"
    (( ${#text} <= 120 )) || text="${text:0:120}..."
    printf '%s' "${text}"
}

fail() {
    log_error "$1"
    exit 1
}

# wait_exit <timeout>: sets CONSUMER_STATUS once the consumer has exited, or returns 1 if it is still running at the
# deadline. SECONDS counts whole seconds, so the deadline is one past the timeout.
wait_exit() {
    local deadline=$(( SECONDS + $1 + 1 ))
    while kill -0 "${CONSUMER_PID}" 2>/dev/null; do
        (( SECONDS < deadline )) || return 1
        sleep 0.2
    done
    CONSUMER_STATUS=0
    wait "${CONSUMER_PID}" || CONSUMER_STATUS=$?
    CONSUMER_PID=""
}

cleanup() {
    local rc=$?
    set +o errexit
    trap - EXIT INT TERM
    if [[ -n "${CONSUMER_PID}" ]]; then
        kill -INT "${CONSUMER_PID}" 2>/dev/null
        if ! wait_exit "${STOP_TIMEOUT}"; then
            kill -KILL "${CONSUMER_PID}" 2>/dev/null
            wait "${CONSUMER_PID}" 2>/dev/null
            log_error "cleanup: the consumer did not stop within ${STOP_TIMEOUT}s and was killed"
            (( rc )) || rc=1
        fi
        show_log "consumer output" "${WORK}/consumer.log"
    fi
    if [[ -n "${WORK}" ]] && ! rm -rf "${WORK}"; then
        log_error "cleanup: unable to remove '${WORK}'"
        (( rc )) || rc=1
    fi
    echo >&2
    if (( rc == 0 )); then
        log_pass "packed-consumer: PASSED"
        summary_line "- Node SDK packed consumer: PASSED"
    else
        log_error "packed-consumer: FAILED (exit ${rc})"
        summary_line "- Node SDK packed consumer: **FAILED**"
    fi
    exit "${rc}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# ============================================================
# Preflight
# ============================================================

if [[ -z "${ZROK2_API_ENDPOINT:-}" || -z "${ZROK2_ADMIN_TOKEN:-}" ]]; then
    fail "ZROK2_API_ENDPOINT and ZROK2_ADMIN_TOKEN must both be set"
fi
FRONTEND_SCHEME="${ZROK2_FRONTEND_SCHEME:-}"
FRONTEND_PORT="${ZROK2_FRONTEND_PORT:-}"
if [[ "${FRONTEND_SCHEME}" != "http" && "${FRONTEND_SCHEME}" != "https" ]]; then
    fail "ZROK2_FRONTEND_SCHEME must be http or https, not '$(sanitize "${FRONTEND_SCHEME}")'"
fi
if ! [[ "${FRONTEND_PORT}" =~ ^[1-9][0-9]{0,4}$ ]] || (( FRONTEND_PORT > 65535 )); then
    fail "ZROK2_FRONTEND_PORT must be a port number from 1 to 65535, not '$(sanitize "${FRONTEND_PORT}")'"
fi
for tool in node npm curl; do
    command -v "${tool}" >/dev/null || fail "${tool} not found"
done
NODE_VERSION="$(node --version)"
if ! [[ "${NODE_VERSION}" =~ ^v22\.(1[89]|[2-9][0-9])\.[0-9]+$ ]]; then
    fail "Node.js 22.18 or later on the 22.x line is required, not '$(sanitize "${NODE_VERSION}")'"
fi
# the admin token stays a shell variable of this script, for the account's creation: npm, the build and the consumer
# never receive it
export -n ZROK2_ADMIN_TOKEN
WORK="$(mktemp -d "${TMPDIR:-/tmp}/zrok2-node-consumer.XXXXXX")"
log_info "Node.js ${NODE_VERSION}, npm $(npm --version)"

# ============================================================
# Build and pack the SDK from this checkout
# ============================================================

mkdir -p "${WORK}/pack"
if ! (cd "${SDK_DIR}" && npm ci --no-audit --no-fund && npm run build && npm pack --pack-destination "${WORK}/pack") \
        > "${WORK}/build.log" 2>&1; then
    show_log "build" "${WORK}/build.log"
    fail "the SDK could not be built and packed"
fi
TARBALLS=("${WORK}"/pack/*.tgz)
if (( ${#TARBALLS[@]} != 1 )) || [[ ! -f "${TARBALLS[0]}" ]]; then
    show_log "build" "${WORK}/build.log"
    fail "npm pack did not leave exactly one tarball"
fi
TARBALL="${TARBALLS[0]}"
TARBALL_SHA256="$(sha256sum < "${TARBALL}" | cut -d' ' -f1)"
log_pass "packed '$(basename "${TARBALL}")' (sha256 ${TARBALL_SHA256})"
summary_line "- Node SDK tarball: \`$(basename "${TARBALL}")\`, sha256 \`${TARBALL_SHA256}\`, Node.js \`${NODE_VERSION}\`"

# ============================================================
# Install the tarball in a clean consumer
# ============================================================

CONSUMER_DIR="${WORK}/consumer"
mkdir -p "${CONSUMER_DIR}"
printf '{"name":"zrok2-node-sdk-consumer","version":"0.0.0","private":true,"type":"module"}\n' > "${CONSUMER_DIR}/package.json"
cp "${SCRIPT_DIR}/consumer.mjs" "${CONSUMER_DIR}/consumer.mjs"
if ! (cd "${CONSUMER_DIR}" && npm install --no-audit --no-fund "${TARBALL}") > "${WORK}/install.log" 2>&1; then
    show_log "install" "${WORK}/install.log"
    fail "the tarball could not be installed in a clean consumer"
fi
INSTALLED="${CONSUMER_DIR}/node_modules/@openziti/zrok2"
if [[ -L "${INSTALLED}" || ! -f "${INSTALLED}/package.json" ]]; then
    fail "the consumer has no installed copy of '@openziti/zrok2'"
fi
log_pass "installed the tarball in a clean consumer at '${CONSUMER_DIR}'"

# ============================================================
# A scenario account, and a fresh home
# ============================================================

EMAIL="scenario-node-sdk-consumer-$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')@zrok.internal"
PASSWORD="$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
umask 077
printf 'X-TOKEN: %s\n' "${ZROK2_ADMIN_TOKEN}" > "${WORK}/admin.header"
printf '{"email":"%s","password":"%s"}' "${EMAIL}" "${PASSWORD}" > "${WORK}/account.json"
STATUS="$(curl --silent --max-time "${REQUEST_TIMEOUT}" --header @"${WORK}/admin.header" \
    --header 'Content-Type: application/zrok.v1+json' --data @"${WORK}/account.json" \
    --output "${WORK}/account.out" --write-out '%{http_code}' "${ZROK2_API_ENDPOINT%/}/api/v2/account" 2>/dev/null || true)"
rm -f "${WORK}/admin.header" "${WORK}/account.json"
if [[ "${STATUS}" == 201 ]]; then
    ACCOUNT_TOKEN="$(node -e 'const t = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8")).accountToken;
        if (typeof t === "string" && /^[A-Za-z0-9_-]+$/.test(t)) process.stdout.write(t);' "${WORK}/account.out" 2>/dev/null || true)"
fi
rm -f "${WORK}/account.out"
if [[ -z "${ACCOUNT_TOKEN}" ]]; then
    fail "could not create the scenario account '${EMAIL}' (status '$(sanitize "${STATUS}")')"
fi
if [[ "${GITHUB_ACTIONS:-}" == "true" ]]; then
    echo "::add-mask::${ACCOUNT_TOKEN}"
fi
log_pass "created the scenario account '${EMAIL}'"

HOME_DIR="${WORK}/home"
mkdir -p "${HOME_DIR}/.zrok2"
echo '{"v":"v0.4"}' > "${HOME_DIR}/.zrok2/metadata.json"

# ============================================================
# The consumer shares a unique response through express(share)
# ============================================================

RESPONSE="zrok2-node-sdk-consumer-$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
printf '%s' "${RESPONSE}" > "${WORK}/expected"

# the consumer gets only what it needs: neither the admin token nor anything else of this script's environment. it
# replaces a subshell whose SIGINT is restored, since bash starts background commands with SIGINT ignored.
( trap - INT; cd "${CONSUMER_DIR}" && exec env -i HOME="${HOME_DIR}" PATH="${PATH}" LANG=C.UTF-8 \
    ZROK2_API_ENDPOINT="${ZROK2_API_ENDPOINT}" ZROK2_CONSUMER_ACCOUNT_TOKEN="${ACCOUNT_TOKEN}" \
    ZROK2_CONSUMER_RESPONSE="${RESPONSE}" node consumer.mjs ) < /dev/null > "${WORK}/consumer.log" 2>&1 &
CONSUMER_PID=$!

# wait for its ready line, failing if it exits first
deadline=$(( SECONDS + READY_TIMEOUT + 1 ))
until READY="$(grep -m1 "^consumer: ready '" "${WORK}/consumer.log" 2>/dev/null)"; do
    if ! kill -0 "${CONSUMER_PID}" 2>/dev/null; then
        wait_exit 0 || true
        show_log "consumer output" "${WORK}/consumer.log"
        fail "the consumer exited with status ${CONSUMER_STATUS} before it was ready"
    fi
    if (( SECONDS >= deadline )); then
        fail "the consumer was not ready after ${READY_TIMEOUT}s"
    fi
    sleep 0.2
done
grep -m1 '^consumer: node ' "${WORK}/consumer.log" | sed 's/^consumer: /INFO: consumer: /' >&2 || true

# zrok v2 reports a public share's endpoint as a bare host name, '<name>.<namespace>'; anything else is refused
ENDPOINT="${READY#"consumer: ready '"}"
ENDPOINT="${ENDPOINT%"'"}"
LABEL='[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?'
if (( ${#ENDPOINT} > 253 )) || ! [[ "${ENDPOINT}" =~ ^${LABEL}(\.${LABEL})+$ ]] || [[ "${ENDPOINT}" =~ ^[0-9.]+$ ]]; then
    fail "malformed endpoint '$(sanitize "${ENDPOINT}")': expected a host name such as '<name>.<namespace>'"
fi
URL="${FRONTEND_SCHEME}://${ENDPOINT}:${FRONTEND_PORT}/"
log_info "the consumer shares '${ENDPOINT}', fetched at '${URL}' through the frontend on 127.0.0.1"

# the frontend's host name is pinned to the loopback address, as the end-to-end scenarios do, so no DNS is needed.
# the first fetch may come before the share's terminator is in place, so it polls until the deadline.
SEEN="nothing"
deadline=$(( SECONDS + READY_TIMEOUT + 1 ))
while :; do
    rm -f "${WORK}/body"
    CURL_STATUS=0
    CODE="$(curl --silent --max-time "${REQUEST_TIMEOUT}" --resolve "${ENDPOINT}:${FRONTEND_PORT}:127.0.0.1" \
        --output "${WORK}/body" --write-out '%{http_code}' "${URL}" 2>/dev/null)" || CURL_STATUS=$?
    # a delivery counts only when curl completed it: a body cut short can still hold the expected bytes
    if (( CURL_STATUS == 0 )) && [[ "${CODE}" == 200 ]] && cmp -s "${WORK}/body" "${WORK}/expected"; then
        break
    fi
    if (( CURL_STATUS != 0 )); then
        SEEN="no complete response (curl exit ${CURL_STATUS}, status ${CODE:-000})"
    elif [[ -f "${WORK}/body" ]]; then
        SEEN="status ${CODE} with $(wc -c < "${WORK}/body" | tr -d ' ') bytes that are not the response"
    else
        SEEN="status ${CODE:-000} with no body"
    fi
    if ! kill -0 "${CONSUMER_PID}" 2>/dev/null; then
        wait_exit 0 || true
        show_log "consumer output" "${WORK}/consumer.log"
        fail "the consumer exited with status ${CONSUMER_STATUS} before its response was delivered"
    fi
    if (( SECONDS >= deadline )); then
        fail "'${URL}' answered ${SEEN}, not the consumer's response, within ${READY_TIMEOUT}s"
    fi
    sleep 1
done
log_pass "'${URL}' delivered the consumer's response exactly, through the public frontend and OpenZiti"

# ============================================================
# Release and stop
# ============================================================

kill -INT "${CONSUMER_PID}" 2>/dev/null || fail "the consumer exited before it was stopped"
if ! wait_exit "${STOP_TIMEOUT}"; then
    fail "the consumer did not release and stop within ${STOP_TIMEOUT}s of SIGINT"
fi
if (( CONSUMER_STATUS != 0 )) || ! grep -qx 'consumer: released' "${WORK}/consumer.log"; then
    show_log "consumer output" "${WORK}/consumer.log"
    fail "the consumer exited with status ${CONSUMER_STATUS} without releasing its share and environment"
fi
log_pass "the consumer released its share, disabled its environment and stopped"

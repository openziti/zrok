#!/usr/bin/env bash

# Exercise the Python SDK examples against a live zrok2 instance. Each example must deliver traffic:
#
#   proxy        a public share returns the target's content through the share's frontend
#   http-server  a public share returns the example's response through the share's frontend
#   pastebin     a private share transfers the exact supplied content to a second process
#
# Any missing dependency, crash, readiness timeout, unreachable share, wrong content, failed transfer or child that
# does not stop on request fails the run. Nothing is skipped.
#
# Each example gets its own temporary HOME, so common.get_root() creates an account with the admin token and enables
# an environment. Every child process, log and HOME lives under one temporary directory, which is removed on exit
# after the children are stopped. The admin token is never traced or printed.
#
# A clean stop gives the examples' exit handlers the chance to release the share and disable the environment, but it
# does not show that they did: those handlers can fail without changing the exit status. This script does not check
# the controller; verify that shares, accesses and environments are gone there.
#
# zrok v2 reports a public share's frontend endpoint as a host name, '<name>.<namespace>'. The scheme and port belong
# to the instance's public frontend, so the harness is given them and requests '<scheme>://<host>:<port>/', as the Go
# canary does. A missing, empty or malformed endpoint fails the run; the harness never falls back to the local target.
#
# Requires:
#   ZROK2_API_ENDPOINT     controller URL
#   ZROK2_ADMIN_TOKEN      admin secret for account creation
#   ZROK2_FRONTEND_SCHEME  the public frontend's scheme, http or https
#   ZROK2_FRONTEND_PORT    the public frontend's port
#   sdk/python/.venv       with the SDK and the examples' requirements installed
#   curl
#
# Optional, in seconds:
#   ZROK2_EXAMPLES_READY_TIMEOUT     an example's readiness, and a share's delivery (default 60)
#   ZROK2_EXAMPLES_STOP_TIMEOUT      an example's exit after a stop request (default 20)
#   ZROK2_EXAMPLES_REQUEST_TIMEOUT   a single request (default 10)
#
# Usage:
#   ZROK2_API_ENDPOINT=http://localhost:18080 ZROK2_ADMIN_TOKEN=<token> ZROK2_FRONTEND_SCHEME=http \
#       ZROK2_FRONTEND_PORT=8080 bash sdk/python/examples/test-examples.bash

set -o errexit
set -o nounset
set -o pipefail

READY_TIMEOUT="${ZROK2_EXAMPLES_READY_TIMEOUT:-60}"
STOP_TIMEOUT="${ZROK2_EXAMPLES_STOP_TIMEOUT:-20}"
REQUEST_TIMEOUT="${ZROK2_EXAMPLES_REQUEST_TIMEOUT:-10}"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
VENV="${REPO_ROOT}/sdk/python/.venv"
PYTHON="${VENV}/bin/python3"

log_info()  { printf 'INFO: %s\n' "$1" >&2; }
log_pass()  { printf 'PASS: %s\n' "$1" >&2; }
log_error() { printf 'ERROR: %s\n' "$1" >&2; }

# the children this script started, and their names; a stopped child leaves both lists
CHILD_PIDS=()
CHILD_NAMES=()
WORK=""
CHILD_PID=""
CHILD_STATUS=""

# print the end of a child's log for diagnosis: the admin token removed, control characters replaced with '?', and
# every line prefixed, so no line the child wrote can act as a workflow command on a runner
show_log() {
    local name="$1" file="$2" line
    [[ -f "${file}" ]] || return 0
    echo "----- ${name}: $(basename "${file}") -----" >&2
    while IFS= read -r line || [[ -n "${line}" ]]; do
        [[ -n "${ZROK2_ADMIN_TOKEN:-}" ]] && line="${line//"${ZROK2_ADMIN_TOKEN}"/[redacted]}"
        line="${line//[[:cntrl:]]/?}"
        printf '    | %s\n' "${line}" >&2
    done < <(tail -n 40 "${file}")
}

# sanitize <text>; sets SANITIZED to the text with the admin token removed, every character outside a conservative
# set replaced with '?', and at most 120 characters, so a value quoted in a message cannot carry a credential or a
# control sequence
SANITIZED=""
sanitize() {
    local text="$1"
    [[ -n "${ZROK2_ADMIN_TOKEN:-}" ]] && text="${text//"${ZROK2_ADMIN_TOKEN}"/[redacted]}"
    text="${text//[^A-Za-z0-9._:\/\[\] -]/?}"
    if (( ${#text} > 120 )); then
        text="${text:0:120}..."
    fi
    SANITIZED="${text}"
}

fail() {
    log_error "$1"
    exit 1
}

forget_child() {
    local pid="$1" i
    for i in "${!CHILD_PIDS[@]}"; do
        if [[ "${CHILD_PIDS[i]}" == "${pid}" ]]; then
            unset 'CHILD_PIDS[i]' 'CHILD_NAMES[i]'
        fi
    done
}

# start_child <name> <home> <stdin> <stdout> <stderr> <cmd...>; sets CHILD_PID. the command replaces a subshell of
# this script, so its pid is the one this script signals and waits for. without job control bash starts background
# commands with SIGINT ignored, and python keeps an ignored SIGINT, so the subshell restores it before the exec.
start_child() {
    local name="$1" home="$2" input="$3" out="$4" err="$5"
    shift 5
    ( trap - INT; HOME="${home}" PYTHONUNBUFFERED=1 exec "$@" ) < "${input}" > "${out}" 2> "${err}" &
    CHILD_PID=$!
    CHILD_PIDS+=("${CHILD_PID}")
    CHILD_NAMES+=("${name}")
}

# reap <pid>; sets CHILD_STATUS to the exit status of a child that has exited
reap() {
    CHILD_STATUS=0
    wait "$1" || CHILD_STATUS=$?
    forget_child "$1"
}

# wait_ready <name> <pid> <file> <pattern> [<log>]; returns when the pattern appears, fails if the child exits first or
# the readiness timeout passes, showing the log (by default the file)
wait_ready() {
    local name="$1" pid="$2" file="$3" pattern="$4" log="${5:-$3}" deadline=$(( SECONDS + READY_TIMEOUT + 1 ))
    while (( SECONDS < deadline )); do
        if grep -q -- "${pattern}" "${file}" 2>/dev/null; then
            return 0
        fi
        if ! kill -0 "${pid}" 2>/dev/null; then
            reap "${pid}"
            show_log "${name}" "${log}"
            fail "${name}: exited with status ${CHILD_STATUS} before it was ready"
        fi
        sleep 0.2
    done
    show_log "${name}" "${log}"
    fail "${name}: not ready after ${READY_TIMEOUT}s"
}

# SECONDS counts whole seconds, so each deadline is one past the timeout to wait at least that long
# wait_exit <pid> <timeout>; sets CHILD_STATUS, or returns 1 if the child is still running at the deadline
wait_exit() {
    local pid="$1" deadline=$(( SECONDS + $2 + 1 ))
    while kill -0 "${pid}" 2>/dev/null; do
        if (( SECONDS >= deadline )); then
            return 1
        fi
        sleep 0.2
    done
    reap "${pid}"
    return 0
}

# stop_child <name> <pid> <log>; asks the child to stop with SIGINT, which runs its exit handlers (unlike SIGTERM,
# which skips them). a child that is still running at the stop timeout is killed, and fails the run. a clean exit
# does not show that the handlers released anything on the controller.
stop_child() {
    local name="$1" pid="$2" file="$3"
    kill -INT "${pid}" 2>/dev/null || true
    if ! wait_exit "${pid}" "${STOP_TIMEOUT}"; then
        kill -KILL "${pid}" 2>/dev/null || true
        reap "${pid}"
        show_log "${name}" "${file}"
        fail "${name}: did not stop within ${STOP_TIMEOUT}s of SIGINT and was killed"
    fi
    # 130 is python's exit on an unhandled KeyboardInterrupt, after its exit handlers have run
    if (( CHILD_STATUS != 0 && CHILD_STATUS != 130 )); then
        show_log "${name}" "${file}"
        fail "${name}: exited with status ${CHILD_STATUS} when stopped"
    fi
}

cleanup() {
    local rc=$? i pid name
    set +o errexit
    trap - EXIT INT TERM
    for i in "${!CHILD_PIDS[@]}"; do
        pid="${CHILD_PIDS[i]}"
        name="${CHILD_NAMES[i]}"
        kill -INT "${pid}" 2>/dev/null
        if ! wait_exit "${pid}" "${STOP_TIMEOUT}"; then
            kill -KILL "${pid}" 2>/dev/null
            reap "${pid}"
            log_error "cleanup: ${name} did not stop within ${STOP_TIMEOUT}s and was killed"
            (( rc == 0 )) && rc=1
        fi
    done
    if [[ -n "${WORK}" ]] && ! rm -rf "${WORK}"; then
        log_error "cleanup: unable to remove '${WORK}'"
        (( rc == 0 )) && rc=1
    fi
    echo >&2
    if (( rc == 0 )); then
        log_pass "test-examples: PASSED"
    else
        log_error "test-examples: FAILED (exit ${rc})"
    fi
    exit "${rc}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [[ -z "${ZROK2_API_ENDPOINT:-}" || -z "${ZROK2_ADMIN_TOKEN:-}" ]]; then
    fail "ZROK2_API_ENDPOINT and ZROK2_ADMIN_TOKEN must both be set"
fi
FRONTEND_SCHEME="${ZROK2_FRONTEND_SCHEME:-}"
FRONTEND_PORT="${ZROK2_FRONTEND_PORT:-}"
if [[ "${FRONTEND_SCHEME}" != "http" && "${FRONTEND_SCHEME}" != "https" ]]; then
    sanitize "${FRONTEND_SCHEME}"
    fail "ZROK2_FRONTEND_SCHEME must be http or https, not '${SANITIZED}'"
fi
if ! [[ "${FRONTEND_PORT}" =~ ^[1-9][0-9]{0,4}$ ]] || (( FRONTEND_PORT > 65535 )); then
    sanitize "${FRONTEND_PORT}"
    fail "ZROK2_FRONTEND_PORT must be a port number from 1 to 65535, not '${SANITIZED}'"
fi
WORK="$(mktemp -d "${TMPDIR:-/tmp}/zrok2-examples.XXXXXX")"

# new_home <name>; creates a HOME with only metadata and the API endpoint, so the example enables a fresh environment
HOME_DIR=""
new_home() {
    HOME_DIR="${WORK}/$1/home"
    mkdir -p "${HOME_DIR}/.zrok2"
    echo '{"v":"v0.4"}' > "${HOME_DIR}/.zrok2/metadata.json"
    printf '{"apiEndpoint":"%s"}' "${ZROK2_API_ENDPOINT}" > "${HOME_DIR}/.zrok2/config.json"
}

# fetch <url> <file>; returns curl's status and leaves the body in the file
fetch() {
    curl --silent --show-error --fail --max-time "${REQUEST_TIMEOUT}" --output "$2" "$1" 2>> "${WORK}/curl.log"
}

# expect_content <name> <url> <expected-file> <log>; polls until the url returns exactly the expected body, failing
# at the readiness timeout with what it saw last and the child's log
expect_content() {
    local name="$1" url="$2" expected="$3" log="$4" deadline=$(( SECONDS + READY_TIMEOUT + 1 )) body="${WORK}/$1/body" seen="nothing"
    while (( SECONDS < deadline )); do
        if fetch "${url}" "${body}"; then
            if cmp -s "${body}" "${expected}"; then
                return 0
            fi
            seen="a different body ($(wc -c < "${body}" | tr -d ' ') bytes)"
        else
            seen="no response"
        fi
        sleep 1
    done
    show_log "${name}" "${log}"
    fail "${name}: delivery failed: '${url}' returned ${seen} instead of the expected content within ${READY_TIMEOUT}s"
}

# frontend_url <name> <file> <prefix> <target>; reads the endpoints the child reported on the first line holding the
# prefix, and sets ENDPOINT to the first of them and URL to the frontend url for it. zrok v2 reports each endpoint as
# a bare host name, so anything else fails: no endpoints, an empty first entry, a scheme, a port, a path, an address
# or a single label. the url is built from the frontend's scheme and port alone, never from the target.
ENDPOINT=""
URL=""
frontend_url() {
    local name="$1" file="$2" prefix="$3" target="$4" line list label
    line="$(grep -m1 -- "${prefix}" "${file}" || true)"
    if [[ -z "${line}" ]]; then
        show_log "${name}" "${file}"
        fail "${name}: no endpoint line in its output"
    fi
    list="${line#*"${prefix}"}"
    list="${list#"${list%%[![:space:]]*}"}"
    list="${list%"${list##*[![:space:]]}"}"
    if [[ -z "${list}" ]]; then
        show_log "${name}" "${file}"
        fail "${name}: empty endpoint list: the share has no frontend endpoint"
    fi
    ENDPOINT="${list%%,*}"
    ENDPOINT="${ENDPOINT%"${ENDPOINT##*[![:space:]]}"}"
    label='[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?'
    if [[ -z "${ENDPOINT}" ]] || (( ${#ENDPOINT} > 253 )) || ! [[ "${ENDPOINT}" =~ ^${label}(\.${label})+$ ]] \
            || [[ "${ENDPOINT}" =~ ^[0-9.]+$ ]]; then
        sanitize "${ENDPOINT}"
        show_log "${name}" "${file}"
        fail "${name}: malformed endpoint '${SANITIZED}': expected a host name such as '<name>.<namespace>'"
    fi
    URL="${FRONTEND_SCHEME}://${ENDPOINT}:${FRONTEND_PORT}/"
    if [[ -n "${target}" && "${URL}" == "${target%/}/"* ]]; then
        show_log "${name}" "${file}"
        fail "${name}: its endpoint is the target itself"
    fi
}

# ============================================================
# Preflight
# ============================================================

[[ -x "${PYTHON}" ]] || fail "python not found at '${PYTHON}'; create the venv and install the SDK and example requirements"
command -v curl >/dev/null || fail "curl not found"
if ! "${PYTHON}" -c 'import flask, waitress, requests, openziti, zrok2, zrok2.decor, zrok2.proxy, zrok2.listener, zrok2.dialer' \
        > "${WORK}/imports.log" 2>&1; then
    show_log "imports" "${WORK}/imports.log"
    fail "the venv at '${VENV}' lacks the SDK or an example requirement"
fi

# ============================================================
# proxy: public share in front of a local target
# ============================================================

log_info "proxy: public share in front of a local target"
mkdir -p "${WORK}/target/site" "${WORK}/proxy"
TARGET_CONTENT="zrok2-proxy-$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
printf '%s\n' "${TARGET_CONTENT}" > "${WORK}/target/site/health"

start_child target "${WORK}/target" /dev/null "${WORK}/target/out.log" "${WORK}/target/err.log" \
    "${PYTHON}" -m http.server 0 --bind 127.0.0.1 --directory "${WORK}/target/site"
TARGET_PID="${CHILD_PID}"
wait_ready target "${TARGET_PID}" "${WORK}/target/out.log" "Serving HTTP on"
TARGET_PORT="$(sed -n 's/.* port \([0-9][0-9]*\).*/\1/p' "${WORK}/target/out.log" | head -n 1)"
[[ -n "${TARGET_PORT}" ]] || fail "target: unable to read its port"
TARGET_URL="http://127.0.0.1:${TARGET_PORT}"
expect_content target "${TARGET_URL}/health" "${WORK}/target/site/health" "${WORK}/target/err.log"

new_home proxy
start_child proxy "${HOME_DIR}" /dev/null "${WORK}/proxy/out.log" "${WORK}/proxy/err.log" \
    "${PYTHON}" "${SCRIPT_DIR}/proxy/proxy.py" "${TARGET_URL}"
PROXY_PID="${CHILD_PID}"
# the proxy logs its target before its endpoints, so read only the endpoint line
wait_ready proxy "${PROXY_PID}" "${WORK}/proxy/err.log" "Access proxy at:"
frontend_url proxy "${WORK}/proxy/err.log" "Access proxy at:" "${TARGET_URL}"
log_info "proxy: endpoint '${ENDPOINT}' at '${URL}'"
expect_content proxy "${URL}health" "${WORK}/target/site/health" "${WORK}/proxy/err.log"
log_pass "proxy: the public share returned the target's content"
stop_child proxy "${PROXY_PID}" "${WORK}/proxy/err.log"
stop_child target "${TARGET_PID}" "${WORK}/target/err.log"

# ============================================================
# http-server: public share served by the example
# ============================================================

log_info "http-server: public share served by the example"
mkdir -p "${WORK}/http-server"
printf '%s' "Look! It's zrok!" > "${WORK}/http-server/expected"
new_home http-server
start_child http-server "${HOME_DIR}" /dev/null "${WORK}/http-server/out.log" "${WORK}/http-server/err.log" \
    "${PYTHON}" "${SCRIPT_DIR}/http-server/server.py"
SERVER_PID="${CHILD_PID}"
wait_ready http-server "${SERVER_PID}" "${WORK}/http-server/out.log" "Access server at the following endpoints:"
frontend_url http-server "${WORK}/http-server/out.log" "Access server at the following endpoints:" ""
log_info "http-server: endpoint '${ENDPOINT}' at '${URL}'"
expect_content http-server "${URL}" "${WORK}/http-server/expected" "${WORK}/http-server/err.log"
log_pass "http-server: the public share returned the example's response"
stop_child http-server "${SERVER_PID}" "${WORK}/http-server/err.log"

# ============================================================
# pastebin: private share, copyto and pastefrom
# ============================================================

log_info "pastebin: private share, copyto and pastefrom"
mkdir -p "${WORK}/pastebin"
NONCE="$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
printf 'zrok2 pastebin %s\nsecond line\t%s' "${NONCE}" "${NONCE}" > "${WORK}/pastebin/input"
new_home pastebin
start_child copyto "${HOME_DIR}" "${WORK}/pastebin/input" "${WORK}/pastebin/copyto.log" "${WORK}/pastebin/copyto.err" \
    "${PYTHON}" "${SCRIPT_DIR}/pastebin/pastebin.py" copyto
COPYTO_PID="${CHILD_PID}"
wait_ready copyto "${COPYTO_PID}" "${WORK}/pastebin/copyto.log" "pastebin.py pastefrom " "${WORK}/pastebin/copyto.err"
SHARE_TOKEN="$(sed -n "s/.*pastebin.py pastefrom \([^' ]*\).*/\1/p" "${WORK}/pastebin/copyto.log" | head -n 1)"
[[ -n "${SHARE_TOKEN}" ]] || fail "copyto: no share token in its output"

# pastefrom_failed <n> <message>; fails a pastefrom, showing what both sides logged. a copyto that is no longer running
# is reported with its status, since the receiver cannot succeed without it
pastefrom_failed() {
    local n="$1" message="$2"
    show_log "pastefrom-${n}" "${WORK}/pastebin/pastefrom-${n}.err"
    show_log copyto "${WORK}/pastebin/copyto.err"
    if ! kill -0 "${COPYTO_PID}" 2>/dev/null; then
        reap "${COPYTO_PID}"
        log_error "copyto: exited with status ${CHILD_STATUS} before pastefrom-${n} finished"
    fi
    fail "pastefrom-${n}: ${message}"
}

# pastefrom <n>; runs one pastefrom in copyto's environment and requires the exact content
pastefrom() {
    local out="${WORK}/pastebin/pastefrom-$1.log" err="${WORK}/pastebin/pastefrom-$1.err" got
    start_child "pastefrom-$1" "${HOME_DIR}" /dev/null "${out}" "${err}" \
        "${PYTHON}" "${SCRIPT_DIR}/pastebin/pastebin.py" pastefrom "${SHARE_TOKEN}"
    local pid="${CHILD_PID}"
    if ! wait_exit "${pid}" "${READY_TIMEOUT}"; then
        kill -KILL "${pid}" 2>/dev/null || true
        reap "${pid}"
        pastefrom_failed "$1" "did not finish within ${READY_TIMEOUT}s"
    fi
    if (( CHILD_STATUS != 0 )); then
        pastefrom_failed "$1" "exited with status ${CHILD_STATUS}"
    fi
    # pastefrom prints what it received followed by one newline
    got="${WORK}/pastebin/got-$1"
    head -c "$(( $(wc -c < "${out}") - 1 ))" "${out}" > "${got}" 2>/dev/null || true
    if ! cmp -s "${got}" "${WORK}/pastebin/input" || [[ "$(tail -c 1 "${out}" | od -An -tx1 | tr -d ' ')" != "0a" ]]; then
        pastefrom_failed "$1" "received $(wc -c < "${out}" | tr -d ' ') bytes that do not match the $(wc -c < "${WORK}/pastebin/input" | tr -d ' ') supplied"
    fi
}

pastefrom 1
log_pass "pastebin: pastefrom received the exact content from copyto"

# on SIGINT copyto stops before its next accept, or, if it is already waiting in accept, after the next connection.
# it gets a moment to stop on its own; otherwise a second pastefrom both releases it and checks the content again.
kill -INT "${COPYTO_PID}" 2>/dev/null || fail "copyto: exited before it was stopped"
if ! wait_exit "${COPYTO_PID}" 2; then
    pastefrom 2
    if ! wait_exit "${COPYTO_PID}" "${STOP_TIMEOUT}"; then
        kill -KILL "${COPYTO_PID}" 2>/dev/null || true
        reap "${COPYTO_PID}"
        show_log copyto "${WORK}/pastebin/copyto.err"
        fail "copyto: did not stop within ${STOP_TIMEOUT}s of its last connection and was killed"
    fi
fi
if (( CHILD_STATUS != 0 )); then
    show_log copyto "${WORK}/pastebin/copyto.err"
    fail "copyto: exited with status ${CHILD_STATUS} when stopped"
fi
log_pass "pastebin: copyto stopped"

log_pass "all example tests passed"

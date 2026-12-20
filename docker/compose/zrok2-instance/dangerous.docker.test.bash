#!/usr/bin/env bash

# Test the documented Docker Compose self-hosting deployment of zrok2.
# Builds zrok2 from source, starts the full stack, runs Python SDK
# integration tests against the live API, then tears down.
#
# Usage:
#   dangerous.docker.test.bash [OPTIONS]
#
# Options:
#   --source-dir <dir>       zrok source tree root (default: auto-detected)
#   --ziti-repo <repo>       Ziti image repo prefix (default: docker.io/openziti)
#   --ziti-tag <tag>         Ziti controller+router image tag (default: latest)
#   --keep                   keep the stack running on exit (for inspection)
#   --only-clean             tear down a kept instance and exit
#   --diagnostics            print the stack's status, redacted, and exit
#
# Environment variables:
#   COMPOSE_FILE  Override compose file list (default: compose.yml:compose.build.yml)
#
# Examples:
#   bash dangerous.docker.test.bash
#   bash dangerous.docker.test.bash --ziti-repo docker.io/openziti --ziti-tag 1.6.14 --keep
#   bash dangerous.docker.test.bash --ziti-repo docker.io/kbingham --ziti-tag latest --keep
#   bash dangerous.docker.test.bash --only-clean
#
# Credentials: the script generates the stack's secrets and prints none of them. Its own messages pass through
# redact, which hides each registered credential, Ziti session tokens and JWTs; the output of every command it runs
# and every diagnostic is redacted as well, and prefixed so that no line of it can act as a workflow command. On a
# GitHub runner (GITHUB_ACTIONS=true) each generated secret is also registered for masking before anything uses
# it. Container logs are shown only within the run that created the stack, where every credential they may carry
# is known; --diagnostics shows status alone. Shell tracing is off because it would print every secret as it is
# used.

set -o errexit
set -o nounset
set -o pipefail
set -o errtrace

# Handle --help/-h before traps and heavy setup
for _arg in "$@"; do
    case "$_arg" in
        --help|-h)
            cat <<'EOF'
Usage: dangerous.docker.test.bash [OPTIONS]

  --source-dir <dir>       zrok source tree root (default: auto-detected)
  --ziti-repo <repo>       Ziti image repo prefix (default: docker.io/openziti)
  --ziti-tag <tag>         Ziti controller+router image tag (default: latest)
  --keep                   keep the stack running on exit (for inspection)
  --only-clean             tear down a kept instance (volumes included) and exit
  --diagnostics            print the stack's status, redacted, and exit

State from a prior run is always destroyed at the start via 'docker compose
down -v'. Use --keep to leave the stack running for post-mortem inspection.
Use --only-clean to tear down without re-running the test.
EOF
            exit 0
            ;;
    esac
done

# ============================================================
# Credentials
# ============================================================

# every credential the script generates or reads is registered here as soon as it is known, before anything uses
# it. on a GitHub runner, registering also masks it: the command goes to the descriptor saved below, so it reaches
# the runner from inside a command substitution too. elsewhere nothing is printed.
exec {_mask_fd}>&1
_secrets=()

# the last command of a pipeline runs in this shell, so that redact_stream, at the end of one, registers what a
# command hands over (redacted --registering) where the rest of the script, and its later diagnostics, see it
shopt -s lastpipe

register_secret() {
    local _value _line _known
    for _value in "$@"; do
        while IFS= read -r _line; do
            [[ -n "${_line}" ]] || continue
            for _known in "${_secrets[@]}"; do
                [[ "${_known}" != "${_line}" ]] || continue 2
            done
            _secrets+=("${_line}")
            [[ "${GITHUB_ACTIONS:-}" != "true" ]] || printf '::add-mask::%s\n' "${_line}" >&"${_mask_fd}"
        done <<< "${_value}"
    done
}

# redacted whatever their value: the session token 'ziti edge login' prints, and JWTs such as enrollment tokens
_redact_patterns=('Token:[[:space:]]+[^[:space:]]+' 'eyJ[[:alnum:]_-]+[.][[:alnum:]_-]+[.][[:alnum:]_-]*')

# redact <text>: sets _redacted to the text with every registered credential and pattern match replaced
redact() {
    local _text="$1" _secret _re _match _before _out
    for _secret in "${_secrets[@]}"; do
        _text="${_text//"${_secret}"/[redacted]}"
    done
    for _re in "${_redact_patterns[@]}"; do
        _out=""
        while [[ "${_text}" =~ ${_re} ]]; do
            _match="${BASH_REMATCH[0]}"
            _before="${_text%%"${_match}"*}"
            _out+="${_before}[redacted]"
            _text="${_text:$(( ${#_before} + ${#_match} ))}"
        done
        _text="${_out}${_text}"
    done
    _redacted="${_text}"
}

# print_lines <format> <text>: prints text so that no line of it can act as a workflow command. a runner ends a line
# at a line feed, a carriage return or both, and takes a line beginning '::', after blanks, or holding '##[' anywhere
# as a command; so the text's line breaks become line feeds, one at its end dropped, its first line is printed with
# the format, whose one %s is followed by a line break, every further line is prefixed '    | ', and '##[' becomes
# '##[\', which names no command. the format must begin with a printable character or a line break. it fails at the
# first line it cannot write.
print_lines() {
    local _format="$1" _text="$2" _lines _i _command='##[' _inert='##[\'
    _text="${_text//"${_command}"/"${_inert}"}"
    if [[ "${_text}" != *[$'\r\n']* ]]; then
        # shellcheck disable=SC2059
        printf "${_format}" "${_text}"
        return
    fi
    _text="${_text//$'\r\n'/$'\n'}"
    _text="${_text//$'\r'/$'\n'}"
    mapfile -t _lines <<< "${_text%$'\n'}"
    # shellcheck disable=SC2059
    printf "${_format}" "${_lines[0]}" || return
    for (( _i = 1; _i < ${#_lines[@]}; _i++ )); do
        printf '    | %s\n' "${_lines[_i]}" || return
    done
}

# redact_stream: copies its input with every line redacted and printed by print_lines, prefixed, so that no line a
# command prints can act as a workflow command, whether it ends at a line feed, a carriage return or neither. it fails
# at the first line it cannot write. under 'redacted --registering', a line, or a part of one between carriage
# returns, that is exactly a mask command registers its value, in this shell, instead of being copied.
redact_stream() {
    local _line _rest _part _kept
    while IFS= read -r _line || [[ -n "${_line}" ]]; do
        _line="${_line%$'\r'}"
        if (( ${_registering:-0} )) && [[ "${_line}" == *::add-mask::?* ]]; then
            _rest="${_line}"
            _kept=()
            while :; do
                _part="${_rest%%$'\r'*}"
                if [[ "${_part}" == ::add-mask::?* ]]; then
                    register_secret "${_part#::add-mask::}"
                else
                    _kept+=("${_part}")
                fi
                [[ "${_rest}" == *$'\r'* ]] || break
                _rest="${_rest#*$'\r'}"
            done
            (( ${#_kept[@]} )) || continue
            printf -v _line '%s\r' "${_kept[@]}"
            _line="${_line%$'\r'}"
        fi
        redact "${_line}"
        print_lines '    | %s\n' "${_redacted}" || return
    done
}

# redacted [--registering] <command...>: runs a command with both output streams passed through redact_stream to
# standard output. it returns the command's status or, when the command succeeded, the redaction's, so that output
# that could not be redacted and written fails the step rather than passing unseen. the command runs where errexit
# does not apply, so pass a single command, not a sequence. --registering is for the canary alone: it creates an
# account and hands the account's token over as a mask command, on a runner or not, so that it is redacted from
# everything shown afterwards and masked on a runner.
redacted() {
    local _registering=0 _status=0 _statuses
    if [[ "${1:-}" == --registering ]]; then
        _registering=1
        shift
    fi
    { "$@" 2>&1; } | redact_stream || {
        _statuses=("${PIPESTATUS[@]}")
        _status="${_statuses[0]}"
        (( _status )) || _status="${_statuses[1]}"
    }
    return "${_status}"
}

# ============================================================
# Logging
# ============================================================

log_section() { redact "$1"; print_lines '\n\033[1;36m=== %s ===\033[0m\n\n' "${_redacted}" >&2; }
log_info()    { redact "$1"; print_lines '\033[34mINFO:\033[0m %s\n' "${_redacted}" >&2; }
log_error()   { redact "$1"; print_lines '\033[31mERROR:\033[0m %s\n' "${_redacted}" >&2; }
log_pass()    { redact "$1"; print_lines '\033[32mPASS:\033[0m %s\n' "${_redacted}" >&2; }

# ============================================================
# Utilities
# ============================================================

# shellcheck disable=SC2120
generate_password() {
    head -c "${1:-24}" /dev/urandom | base64 -w0
}

retry() {
    local _max="$1" _delay="$2"
    shift 2
    local _attempts="${_max}"
    until ! (( _attempts )) || "$@"; do
        (( _attempts-- ))
        log_info "retry ($(( _max - _attempts ))/${_max}): $*"
        sleep "${_delay}"
    done
    if (( ! _attempts )); then
        log_error "command failed after ${_max} attempts: $*"
        return 1
    fi
}

wait_for_port() {
    local _host="$1" _port="$2" _timeout="${3:-30}"
    local _deadline=$(( SECONDS + _timeout ))
    while (( SECONDS < _deadline )); do
        if nc -z "${_host}" "${_port}" >/dev/null 2>&1; then
            log_info "port ${_host}:${_port} is reachable"
            return 0
        fi
        sleep 1
    done
    log_error "port ${_host}:${_port} not reachable within ${_timeout}s"
    return 1
}

# whether every credential the services' logs may carry is registered. only a run knows: it generated the .env's
# secrets and registered every account token handed over to it. a separate invocation, such as --diagnostics, can
# read the .env back but not the account tokens the canary created, so it never shows the logs.
_credentials_known=0

# diagnostics print selected status fields, and the services' health probes and recent logs when every credential
# they may carry is known. those are third-party output, so every line is redacted and prefixed as well; without
# the credentials, redaction cannot be relied on, and only the status is shown.
dump_logs() {
    (( _credentials_known )) || register_env_secrets
    log_info "compose service status:"
    (cd "${COMPOSE_PROJECT_DIR}" && docker compose ps -a \
        --format '{{.Service}} state={{.State}} health={{.Health}} exit={{.ExitCode}}') 2>/dev/null \
        | redact_stream >&2 || true
    if (( ! _credentials_known )); then
        log_info "health probes and container logs withheld: outside the run that created the stack, not every credential they may carry is known, so they cannot be redacted"
        return 0
    fi
    log_info "container health details:"
    (cd "${COMPOSE_PROJECT_DIR}" && docker compose ps -aq | xargs -r docker inspect \
        --format '{{.Name}} status={{.State.Status}} exit={{.State.ExitCode}} health={{json .State.Health}}') \
        2>/dev/null | redact_stream >&2 || true
    log_info "InfluxDB logs (last 200 lines):"
    (cd "${COMPOSE_PROJECT_DIR}" && docker compose logs --tail=200 influxdb) 2>/dev/null \
        | redact_stream >&2 || true
    log_info "container logs (last 100 lines each):"
    (cd "${COMPOSE_PROJECT_DIR}" && docker compose logs --tail=100) 2>/dev/null \
        | redact_stream >&2 || true
}

# the credentials the script generates into the .env
ENV_SECRETS=(ZROK2_ADMIN_TOKEN ZITI_PWD ZROK2_DB_PASSWORD ZROK2_INFLUX_TOKEN ZROK2_INFLUX_PASSWORD)

# registers the credentials in the instance's .env, for diagnostics run after the script that generated them: the
# status they show is redacted with them, and on a runner they stay masked for the rest of the job
register_env_secrets() {
    [[ -f "${ENV_FILE}" ]] || return 0
    # shellcheck source=/dev/null
    source "${ENV_FILE}"
    local _var
    for _var in "${ENV_SECRETS[@]}"; do
        register_secret "${!_var:-}"
    done
}

# compose_in_project <compose arguments...>: runs docker compose in the instance directory
compose_in_project() { (cd "${COMPOSE_PROJECT_DIR}" && docker compose "$@"); }

# removes the stack, its volumes included. best-effort, as nothing may be running.
compose_down() { compose_in_project --profile metrics --profile canary down -v --remove-orphans 2>/dev/null; }

# ============================================================
# Cleanup
# ============================================================

KEEP=0
COMPOSE_PROJECT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ENV_FILE="${COMPOSE_PROJECT_DIR}/.env"

teardown() {
    log_section "Tear down"
    redacted compose_down || true  # best-effort
}

cleanup_on_exit() {
    local _real_exit=$?
    set +o errexit
    # Catch nounset/syntax errors that bypass the ERR trap.
    if (( _real_exit != 0 && _exit_code == 0 )); then
        _exit_code="${_real_exit}"
        _fail_summary="exited with status ${_real_exit} (may be nounset or syntax error)"
    fi
    if (( KEEP )); then
        log_info "keeping stack (--keep); run with --only-clean to tear down"
    else
        teardown
    fi

    echo >&2
    if (( _exit_code == 0 )); then
        log_pass "dangerous.docker.test: PASSED"
    else
        log_error "dangerous.docker.test: FAILED (exit ${_exit_code})"
        if [[ -n "${_fail_summary}" ]]; then
            log_error "  ${_fail_summary}"
        fi
    fi
}
trap 'cleanup_on_exit; exit $_exit_code' EXIT

_exit_code=0
_fail_summary=""
_err_handler() {
    _exit_code=$?
    trap - ERR
    # the trap runs in the frame of the failed command. when that command was a function, such as redacted or
    # retry, BASH_COMMAND still holds the function's own 'return'.
    local _command="${BASH_COMMAND}"
    [[ "${_command}" != return* ]] || _command="a function called on this line failed"
    _fail_summary="FAILED at line ${BASH_LINENO[0]}: ${_command} (exit ${_exit_code})"
    log_error "${_fail_summary}"
    dump_logs >&2
}
trap '_err_handler' ERR

# ============================================================
# Parse CLI arguments
# ============================================================

usage() {
    trap - EXIT ERR  # don't tear down on usage/help exits
    cat >&2 <<'EOF'
Usage: dangerous.docker.test.bash [OPTIONS]

  --source-dir <dir>       zrok source tree root (default: auto-detected)
  --ziti-repo <repo>       Ziti image repo prefix (default: docker.io/openziti)
  --ziti-tag <tag>         Ziti controller+router image tag (default: latest)
  --keep                   keep the stack running on exit (for inspection)
  --only-clean             tear down a kept instance (volumes included) and exit
  --diagnostics            print the stack's status, redacted, and exit

State from a prior run is always destroyed at the start via 'docker compose
down -v'. Use --keep to leave the stack running for post-mortem inspection.
Use --only-clean to tear down without re-running the test.
EOF
    exit 1
}

SOURCE_DIR=""
ZITI_REPO=""
ZITI_TAG=""
ONLY_CLEAN=0
DIAGNOSTICS=0
while [[ $# -gt 0 ]]; do
    case "$1" in
        --source-dir)  SOURCE_DIR="$2"; shift 2 ;;
        --ziti-repo)   ZITI_REPO="$2"; shift 2 ;;
        --ziti-tag)    ZITI_TAG="$2"; shift 2 ;;
        --keep)        KEEP=1; shift ;;
        --only-clean)  ONLY_CLEAN=1; shift ;;
        --diagnostics) DIAGNOSTICS=1; shift ;;
        *)             usage ;;
    esac
done

if [[ -z "${SOURCE_DIR}" ]]; then
    SOURCE_DIR="$(cd "${COMPOSE_PROJECT_DIR}/../../.." && pwd)"
fi
[[ -d "${SOURCE_DIR}" ]] || { trap - EXIT ERR; log_error "source dir '${SOURCE_DIR}' not found"; exit 1; }

export COMPOSE_FILE="${COMPOSE_FILE:-compose.yml:compose.build.yml}:compose.canary.yml"

if (( ONLY_CLEAN )); then
    trap - EXIT ERR  # teardown is intentional here; don't double-run it on exit
    log_section "Clean only"
    teardown
    log_info "clean complete"
    exit 0
fi

if (( DIAGNOSTICS )); then
    trap - EXIT ERR  # read-only; never tears down, never fails the caller
    log_section "Diagnostics"
    dump_logs
    exit 0
fi

# ============================================================
# Pre-test cleanup: destroy any prior instance
# ============================================================

if [[ -t 0 ]]; then
    cat >&2 <<'WARN'
About to destroy all state from a prior test run:

  Stack:    docker compose down -v (removes containers + named volumes)
  Volumes:  ziti-ctrl-data, ziti-router-data, zrok2-config, pg-data,
            influx-data, rabbitmq-data

Proceeding in 30s. Re-run with </dev/null to skip this delay.
WARN
    sleep 30
fi

log_section "Pre-test cleanup"
# Remove all containers, networks, and named volumes from the compose project.
# Use --profile metrics to include metrics services, and --remove-orphans to
# catch services that may have been renamed or removed between runs.
redacted compose_down || true  # best-effort

# ============================================================
# Phase 1: Generate secrets and write .env
# ============================================================

log_section "Phase 1: Generate secrets"

cp "${COMPOSE_PROJECT_DIR}/.env.example" "${ENV_FILE}"

# .env.example leaves some of these commented out, ZROK2_INFLUX_PASSWORD among them, so a commented line is
# replaced as well: otherwise compose would fall back to its default and never receive the generated value.
for var in "${ENV_SECRETS[@]}"; do
    # shellcheck disable=SC2119
    _secret="$(generate_password)"
    register_secret "${_secret}"
    sed -i "s|^\(# *\)\{0,1\}${var}=.*|${var}=${_secret}|" "${ENV_FILE}"
    if ! grep -q "^${var}=" "${ENV_FILE}"; then
        log_error "'${ENV_FILE}' has no ${var} line to set"
        exit 1
    fi
done
unset _secret
# the pre-test cleanup removed every container, so every log from here on is this run's, and each credential its
# services receive is one the script generated and registered, or an account token handed over and registered
_credentials_known=1
sed -i "s|^ZROK2_DNS_ZONE=.*|ZROK2_DNS_ZONE=zrok.127.0.0.1.sslip.io|" "${ENV_FILE}"
# Enable the metrics pipeline so we can verify InfluxDB receives data.
sed -i "s|^# ZROK2_METRICS_ENABLED=.*|ZROK2_METRICS_ENABLED=true|" "${ENV_FILE}"
# Pin Ziti image repo and/or tag if specified.
# --ziti-repo docker.io/kbingham → controller image is docker.io/kbingham/ziti-controller
if [[ -n "${ZITI_REPO}" ]]; then
    sed -i "s|^# ZITI_CONTROLLER_IMAGE=.*|ZITI_CONTROLLER_IMAGE=${ZITI_REPO}/ziti-controller|" "${ENV_FILE}"
    sed -i "s|^# ZITI_ROUTER_IMAGE=.*|ZITI_ROUTER_IMAGE=${ZITI_REPO}/ziti-router|" "${ENV_FILE}"
    log_info "using Ziti image repo: ${ZITI_REPO}"
fi
if [[ -n "${ZITI_TAG}" ]]; then
    # Docker image tags use hyphens (e.g., 2.0.0-rc5), not tildes.
    # The same ZITI_LINUX_VERSION variable may contain tildes from deb
    # convention (2.0.0~rc5) or hyphens — normalize to hyphens.
    ZITI_TAG="${ZITI_TAG//\~/-}"
    ZITI_TAG="${ZITI_TAG#v}"
    sed -i "s|^# ZITI_CONTROLLER_TAG=.*|ZITI_CONTROLLER_TAG=${ZITI_TAG}|" "${ENV_FILE}"
    sed -i "s|^# ZITI_ROUTER_TAG=.*|ZITI_ROUTER_TAG=${ZITI_TAG}|" "${ENV_FILE}"
    log_info "using Ziti image tag: ${ZITI_TAG}"
fi

# Load generated values into the environment
# shellcheck source=/dev/null
source "${ENV_FILE}"
export ZROK2_ADMIN_TOKEN ZROK2_API_ENDPOINT
ZROK2_API_ENDPOINT="http://localhost:${ZROK2_CTRL_PORT:-18080}"
export ZROK2_API_ENDPOINT

log_pass "secrets generated and written to ${ENV_FILE}"

# ============================================================
# Phase 2: Build and start the stack
# ============================================================

log_section "Phase 2: Build and start Docker Compose stack"

log_info "building zrok2 and starting the stack (waiting up to 300s for health)..."

compose_up() {
    (cd "${SOURCE_DIR}" && \
        COMPOSE_FILE="${COMPOSE_PROJECT_DIR}/${COMPOSE_FILE}" \
        docker compose -f "${COMPOSE_PROJECT_DIR}/compose.yml" \
                       -f "${COMPOSE_PROJECT_DIR}/compose.build.yml" \
                       --profile metrics \
        up -d --build --wait --wait-timeout 300)
}
redacted compose_up

log_pass "stack is up and healthy"

# Patch the Ziti controller config with fabric.usage event logging, then
# restart the overlay.  We exec into the running controller to append the
# events section, then stop+start (not restart) with the config preserved.
# The router must restart after the controller to re-sync signing keys.
# Patch the Ziti controller config at /ziti-controller/config.yml (the
# controller's working directory, on the ziti-ctrl-data named volume).
# Use sed insertion before known anchors — appending to the end of YAML
# files is unreliably parsed by Go YAML parsers.
log_info "patching Ziti controller with fabric.usage events and metrics reporting..."
patch_ziti_controller() {
    docker compose -f "${COMPOSE_PROJECT_DIR}/compose.yml" \
        exec -T ziti-controller sh -c '
        CONFIG=/ziti-controller/config.yml
        # The volume is now mounted at /ziti-controller (the controller workdir),
        # so the events file is on the shared volume and visible to the metrics
        # bridge at /ziti-data/fabric-usage.json.
        EVENTS_PATH=/ziti-controller/fabric-usage.json

        # Insert events section before identity: if not present.
        if ! grep -q "fabric.usage" "$CONFIG"; then
            sed -i "/^identity:/i\\
\\
events:\\
  jsonLogger:\\
    subscriptions:\\
      - type: fabric.usage\\
        version: 3\\
    handler:\\
      type: file\\
      format: json\\
      path: $EVENTS_PATH\\
" "$CONFIG"
            echo "events section inserted"
        else
            # Fix the events file path if it points to the wrong location.
            sed -i "s|path:.*fabric-usage.json|path: $EVENTS_PATH|" "$CONFIG"
            echo "events path corrected"
        fi

        # Insert network section before identity: for responsive metrics.
        if ! grep -q "metricsReportInterval" "$CONFIG"; then
            sed -i "/^identity:/i\\
\\
network:\\
  intervalAgeThreshold: 5s\\
  metricsReportInterval: 5s\\
" "$CONFIG"
            echo "network metrics section inserted"
        fi

        # Pre-create the events file so the metrics bridge does not panic.
        touch "$EVENTS_PATH"
    '
}
redacted patch_ziti_controller

log_info "restarting Ziti overlay..."
redacted compose_in_project restart ziti-controller
log_info "waiting for the Ziti controller and router agents..."
retry 30 3 redacted docker compose -f "${COMPOSE_PROJECT_DIR}/compose.yml" \
    exec -T ziti-controller ziti agent stats

redacted compose_in_project restart ziti-router
retry 30 3 redacted docker compose -f "${COMPOSE_PROJECT_DIR}/compose.yml" \
    exec -T ziti-router ziti agent stats

# Restart zrok2 services — their Ziti SDK connections are stale after the
# overlay restart (cached router IPs/sessions are invalid).
log_info "restarting zrok2 services..."
redacted compose_in_project restart zrok2-controller
retry 30 3 redacted docker compose -f "${COMPOSE_PROJECT_DIR}/compose.yml" \
    exec -T zrok2-controller curl -sf -o /dev/null \
    -H "Accept: application/zrok.v1+json" http://127.0.0.1:18080/api/v1/version
redacted compose_in_project restart zrok2-frontend
# Restart the metrics bridge so it picks up the now-existing events file.
redacted compose_in_project --profile metrics restart zrok2-metrics-bridge || true
log_pass "stack restarted with events config"

# ============================================================
# Phase 3: Verify API
# ============================================================

log_section "Phase 3: Verify API"

ZROK2_ACCEPT="Accept: application/zrok.v1+json"
retry 10 3 curl -sf -H "${ZROK2_ACCEPT}" \
    "${ZROK2_API_ENDPOINT}/api/v2/versions" >/dev/null

_version=$(curl -sf -H "${ZROK2_ACCEPT}" \
    "${ZROK2_API_ENDPOINT}/api/v2/versions" | \
    grep -oP '"controllerVersion"\s*:\s*"\K[^"]+' || echo "?")
log_pass "API responded: controllerVersion=${_version}"

log_pass "stack verified — ZROK2_API_ENDPOINT=${ZROK2_API_ENDPOINT}; the admin token is in ${ENV_FILE}"

# ============================================================
# Phase 4: Canary looper (exercise shares through the public frontend)
# ============================================================

log_section "Phase 4: Canary public-proxy looper"

# The canary runs in a host-networked container defined in compose.canary.yml.
# Host networking means *.localhost resolves to 127.0.0.1, reaching the
# frontend at its published port.  The canary service creates an account,
# enables an environment, exercises the public frontend, and disables. It
# never prints the account token it creates. Given ZROK2_CANARY_HANDOVER, it
# hands the token over as a mask command, which redacted --registering
# registers in place of showing it, here or on a runner. Everything else it
# prints is redacted and prefixed.
run_canary() { ZROK2_CANARY_HANDOVER=1 compose_in_project run --rm canary; }
redacted --registering run_canary
log_pass "canary public-proxy looper passed"

# ============================================================
# Phase 5: Verify metrics pipeline (InfluxDB has data from canary)
# ============================================================

log_section "Phase 5: Verify metrics pipeline"

# Query InfluxDB inside the influxdb container.  The metrics profile adds
# RabbitMQ + InfluxDB.  Canary traffic from Phase 4 should have produced
# fabric.usage events that flow through the pipeline.
log_info "waiting up to 90s for metrics to appear in InfluxDB..."
_metrics_found=false
for _attempt in $(seq 1 18); do
    _count=$(docker compose -f "${COMPOSE_PROJECT_DIR}/compose.yml" \
        exec -T influxdb influx query \
        'from(bucket: "zrok2") |> range(start: -5m) |> count()' \
        --org zrok2 --token "${ZROK2_INFLUX_TOKEN:-}" --raw 2>/dev/null \
        | grep -c ',' || true)
    if (( _count > 0 )); then
        _metrics_found=true
        break
    fi
    sleep 5
done

if [[ "${_metrics_found}" == "true" ]]; then
    log_pass "metrics pipeline verified: InfluxDB has data (${_count} series)"
else
    log_error "metrics pipeline: no data in InfluxDB after 90s"
    (cd "${COMPOSE_PROJECT_DIR}" && docker compose logs zrok2-metrics-bridge --tail=10) 2>&1 \
        | redact_stream >&2 || true
    (cd "${COMPOSE_PROJECT_DIR}" && docker compose exec -T rabbitmq rabbitmqctl list_queues) 2>&1 \
        | redact_stream >&2 || true
    docker compose -f "${COMPOSE_PROJECT_DIR}/compose.yml" \
        exec -T ziti-controller wc -l /ziti-controller/fabric-usage.json 2>&1 \
        | redact_stream >&2 || true
    exit 1
fi

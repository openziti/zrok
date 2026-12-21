#!/usr/bin/env bash

# Test the documented Docker Compose self-hosting deployment of zrok2.
# Builds one zrok2 image from the source checkout's commit, starts the full
# stack on it, runs the canary and checks the metrics pipeline; the workflow
# then runs the Python SDK tests against the kept stack and tears it down.
#
# Usage:
#   dangerous.docker.test.bash [OPTIONS]
#
# Options:
#   --source-dir <dir>         zrok source tree root (default: auto-detected)
#   --expected-revision <sha>  fail unless the source tree's commit is this one
#   --ziti-repo <repo>         Ziti image repo prefix (default: docker.io/openziti)
#   --ziti-tag <tag>           Ziti controller+router image tag (default: latest)
#   --keep                     keep the stack running on exit (for inspection)
#   --only-clean               tear down a kept instance, verify that it is gone, and exit
#   --diagnostics              print the stack's status, redacted, and exit
#   --inventory                count what remains on a kept instance's controller, and exit
#   --scenarios                run the end-to-end scenarios on a kept instance, release what they created, and exit
#   --recovery                 with --scenarios, also run the dynamic frontend's recovery scenario, which
#                              reconfigures the frontend and interrupts its AMQP subscription
#
# Examples:
#   bash dangerous.docker.test.bash
#   bash dangerous.docker.test.bash --ziti-repo docker.io/openziti --ziti-tag 1.6.14 --keep
#   bash dangerous.docker.test.bash --ziti-repo docker.io/kbingham --ziti-tag latest --keep
#   bash dangerous.docker.test.bash --only-clean
#   bash dangerous.docker.test.bash --scenarios --recovery --expected-revision <sha>
#
# Provenance: the candidate is the source tree's commit, which must be the expected revision when one is given, with
# no uncommitted change to a tracked file. The image is built once, from that commit's files alone (git
# archive), so the instance's .env and other local files never reach the build; it reports the version
# 'v2.0.0-ci [<short commit>]', which the controller's default compatibility patterns accept (the configuration
# entrypoint-init.bash writes sets none), and carries the commit in its org.opencontainers.image.revision label. Every
# zrok2 service, the one-shot zrok2-init and the canary included, runs that image through compose.candidate.yml, which
# never pulls one, so a missing candidate fails the run instead of a published openziti/zrok2 image taking its place.
# The script then checks the controller's reported version, the image every zrok2 container ran and its state (the
# services running, zrok2-init and the canary exited with status 0), records the image IDs and registry digests of
# the others, and fails on any mismatch or missing evidence. The evidence goes to the log and, on a runner, the step
# summary. Without --expected-revision the candidate is the checkout's HEAD, and the result says so.
#
# Inventory and tear down: --inventory, run once the tests against a kept stack have finished, counts what remains
# on its controller, read-only from its database, and fails unless every temporary environment, share and access was
# released and everything else live is a known test fixture or bootstrap resource; an inventory that cannot be read
# fails as well. Every tear down, --only-clean's and a run's own, then checks that no container, network or volume of
# the compose project remains, and fails when one does or the removal itself failed. The images are kept.
#
# Scenarios: --scenarios, run on a kept stack after the Python tests and before --inventory, exercises private access,
# public and named routing and metrics attribution with the zrok2 binary of the candidate's controller container, and,
# with --recovery, the dynamic frontend's recovery of a mapping change and a removal it missed. It releases what it
# created, passed or failed. See the End-to-end scenarios section.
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

  --source-dir <dir>         zrok source tree root (default: auto-detected)
  --expected-revision <sha>  fail unless the source tree's commit is this one
  --ziti-repo <repo>         Ziti image repo prefix (default: docker.io/openziti)
  --ziti-tag <tag>           Ziti controller+router image tag (default: latest)
  --keep                     keep the stack running on exit (for inspection)
  --only-clean               tear down a kept instance (volumes included), verify
                             that it is gone, and exit
  --diagnostics              print the stack's status, redacted, and exit
  --inventory                count what remains on a kept instance's controller, and
                             fail on a temporary resource the tests did not release
  --scenarios                run the end-to-end scenarios on a kept instance (private
                             access, public and named routing, metrics attribution),
                             release what they created, and exit
  --recovery                 with --scenarios, also run the dynamic frontend's recovery
                             scenario, which reconfigures the frontend and interrupts its
                             AMQP subscription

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
        # explicit: bash 5.2 gives a bare return in a function a trap calls the status from before the trap, which
        # would fail every message an ERR handler prints
        return "$?"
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
log_warn()    { redact "$1"; print_lines '\033[33mWARN:\033[0m %s\n' "${_redacted}" >&2; }

# ============================================================
# Candidate identity
# ============================================================

# the candidate is the commit the source checkout holds. every zrok2 artifact the run starts must identify itself as
# built from it, and the evidence is shown in the log and kept in the step summary.
CANDIDATE_REVISION=""
CANDIDATE_SHORT=""

# summary_line <text>: adds a line of evidence to the step summary, when there is one, redacted, with every character
# that is not printable replaced
summary_line() {
    [[ -n "${GITHUB_STEP_SUMMARY:-}" ]] || return 0
    redact "$1"
    printf '%s\n' "${_redacted//[^[:print:]]/?}" >> "${GITHUB_STEP_SUMMARY}"
}

# resolve_candidate <source dir> <expected revision, or empty> <untracked>: sets CANDIDATE_REVISION and
# CANDIDATE_SHORT to the checkout's commit, after checking that it is the expected one, when one is given, and that
# the checkout holds nothing a build would take in under the commit's name: no change to a tracked file and, when
# <untracked> is 'normal', no untracked file outside .gitignore. a build that reads the commit alone passes 'no'.
resolve_candidate() {
    local _dir="$1" _expected="$2" _untracked="$3" _revision _changes
    if [[ -n "${_expected}" && ! "${_expected}" =~ ^[0-9a-f]{40}$ ]]; then
        log_error "the expected revision '${_expected}' is not a full commit hash"
        return 1
    fi
    if ! _revision="$(git -C "${_dir}" rev-parse --verify --quiet 'HEAD^{commit}')" || [[ -z "${_revision}" ]]; then
        log_error "'${_dir}' is not a git checkout with a commit, so the candidate cannot be identified"
        return 1
    fi
    if [[ -n "${_expected}" && "${_revision}" != "${_expected}" ]]; then
        log_error "the checkout holds '${_revision}', not the expected revision '${_expected}'"
        return 1
    fi
    if ! _changes="$(git -C "${_dir}" status --porcelain --untracked-files="${_untracked}")"; then
        log_error "could not read the state of the checkout '${_dir}'"
        return 1
    fi
    if [[ -n "${_changes}" ]]; then
        log_error "the checkout differs from its commit '${_revision}', which would not identify what is built; commit, stash or remove:"
        redact_stream <<< "${_changes}" >&2
        return 1
    fi
    CANDIDATE_REVISION="${_revision}"
    CANDIDATE_SHORT="$(git -C "${_dir}" rev-parse --short "${_revision}")"
    if [[ -n "${_expected}" ]]; then
        log_pass "candidate revision '${CANDIDATE_REVISION}', the expected one"
        summary_line "- candidate revision: \`${CANDIDATE_REVISION}\` (the expected revision)"
    else
        PROVENANCE_NOTE="the candidate is the checkout's HEAD '${CANDIDATE_SHORT}', not checked against an expected revision"
        log_warn "candidate revision '${CANDIDATE_REVISION}': no --expected-revision was given, so it is the checkout's HEAD, not checked against an expected revision"
        summary_line "- candidate revision: \`${CANDIDATE_REVISION}\` (the checkout's HEAD; no expected revision was given)"
    fi
}

# check_identity <what> <reported identity>: whether a build identity, '<version> [<commit>]' as build.String prints
# it, names the candidate. a developer build, which names no commit, does not.
check_identity() {
    local _what="$1" _reported="$2" _commit
    local _identity='^v[0-9]+[.][0-9]+[.][0-9]+[^[:space:]]* \[([0-9a-f]{7,40})\]$'
    if [[ ! "${_reported}" =~ ${_identity} ]]; then
        log_error "${_what} reports '${_reported}', which names no commit: not an identified candidate build"
        return 1
    fi
    _commit="${BASH_REMATCH[1]}"
    if [[ "${CANDIDATE_REVISION}" != "${_commit}"* ]]; then
        log_error "${_what} reports '${_reported}', built from '${_commit}', not the candidate '${CANDIDATE_SHORT}'"
        return 1
    fi
    log_pass "${_what} reports '${_reported}', the candidate"
    summary_line "- ${_what}: \`${_reported}\`"
}

# ============================================================
# Controller inventory
# ============================================================

# what the tests leave on the disposable controller once they have finished, read from its database. every
# temporary environment, share and access must have been released. the test accounts, which no test deletes, and the
# canary's reserved name, which outlives its share by design, are retained and counted by kind, as are the
# bootstrap's public frontend and namespace. anything else that is live is unexpected. soft-deleted rows are not live.
# the query reads counts alone, never an email, token or other value. the store keeps emails in lower case, and
# PostgreSQL's like is case-sensitive, so the patterns are lower case. it uses only SQL that PostgreSQL and sqlite
# share, so that it can be tested on the store's own schema without a server; the session that runs it is read-only.
inventory_sql() {
    cat <<'SQL'
select 'inventory', 'account', case
        when email like 'canary-%@zrok.internal' then 'canary'
        when email like 'integration-test-%@zrok.internal' then 'python-integration'
        when email like 'example-%@zrok.internal' then 'python-example'
        when email like 'integ-testintegration%@zrok.internal' then 'go-integration'
        when email = 'test@example.com' then 'linux-test'
        when email like 'scenario-%@zrok.internal' then 'scenario'
        else 'unexpected' end, count(*)
    from accounts where not deleted group by 3
union all
select 'inventory', 'environment', 'temporary', count(*) from environments where not deleted
union all
select 'inventory', 'share', 'temporary', count(*) from shares where not deleted
union all
select 'inventory', 'access', 'temporary', count(*) from frontends where not deleted and environment_id is not null
union all
select 'inventory', 'frontend', case when public_name = 'public' then 'bootstrap' else 'unexpected' end, count(*)
    from frontends where not deleted and environment_id is null group by 3
union all
select 'inventory', 'namespace', case when token = 'public' then 'bootstrap' else 'unexpected' end, count(*)
    from namespaces where not deleted group by 3
union all
select 'inventory', 'name', case
        when n.reserved and n.name like 'citest-%' and a.email like 'canary-%@zrok.internal' then 'canary-reserved'
        else 'unexpected' end, count(*)
    from names n join accounts a on a.id = n.account_id where not n.deleted group by 3;
SQL
}

# verify_inventory <command...>: runs the inventory in a read-only session of the command, psql on the instance's
# database reading from standard input, and shows each count and its verdict in the log and the step summary. it fails
# when a temporary environment, share or access remains, when anything live is of no known kind, and when the
# inventory cannot be read in full: a failed query, or no count of environments, shares or accesses.
verify_inventory() {
    local _output _status=0 _line _kind _class _count _verdict _failed=0 _found=" " _required
    local -a _other=()
    _output="$({ printf 'set default_transaction_read_only = on;\n'; inventory_sql; } | "$@" 2>&1)" || _status=$?
    summary_line ""
    summary_line "| controller resource | kind | count | verdict |"
    summary_line "| --- | --- | --- | --- |"
    while IFS= read -r _line; do
        if [[ ! "${_line}" =~ ^inventory[|]([a-z]+)[|]([a-z-]+)[|]([0-9]+)$ ]]; then
            [[ -z "${_line}" ]] || _other+=("${_line}")
            continue
        fi
        _kind="${BASH_REMATCH[1]}"
        _class="${BASH_REMATCH[2]}"
        _count="${BASH_REMATCH[3]}"
        case "${_kind}/${_class}" in
            environment/temporary|share/temporary|access/temporary)
                _found+="${_kind} "
                _verdict="released"
                (( _count == 0 )) || _verdict="not released" ;;
            account/canary|account/python-integration|account/python-example|account/go-integration|account/linux-test|\
            account/scenario)
                _verdict="retained test account" ;;
            name/canary-reserved)
                _verdict="retained: the canary's reserved name" ;;
            frontend/bootstrap|namespace/bootstrap)
                _verdict="bootstrap" ;;
            *)
                _verdict="unexpected" ;;
        esac
        if [[ "${_verdict}" == "not released" || "${_verdict}" == unexpected ]]; then
            _failed=1
            log_error "inventory: ${_kind} '${_class}': ${_count} (${_verdict})"
        else
            log_info "inventory: ${_kind} '${_class}': ${_count} (${_verdict})"
        fi
        summary_line "| ${_kind} | ${_class} | ${_count} | ${_verdict} |"
    done <<< "${_output}"
    if (( ${#_other[@]} )); then
        log_info "the inventory session also printed:"
        printf '%s\n' "${_other[@]}" | redact_stream >&2
    fi
    if (( _status )); then
        log_error "the inventory could not be obtained: the query failed (exit ${_status})"
        _failed=2
    fi
    for _required in environment share access; do
        if [[ "${_found}" != *" ${_required} "* ]]; then
            log_error "the inventory could not be obtained in full: it has no ${_required} count"
            _failed=2
        fi
    done
    case "${_failed}" in
        0)
            log_pass "every temporary environment, share and access was released; only retained test fixtures and bootstrap resources remain"
            return 0 ;;
        1)
            summary_line ""
            summary_line "**Unexpected resources remain on the controller.**" ;;
        *)
            summary_line ""
            summary_line "**The controller inventory could not be obtained.**" ;;
    esac
    return 1
}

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

# removes the stack, its volumes included, and the canary's container. best-effort, as nothing may be running.
compose_down() {
    local _status=0
    compose_in_project --profile metrics --profile canary down -v --remove-orphans 2>/dev/null || _status=$?
    remove_canary || true
    return "${_status}"
}

# remove_canary: removes the canary's container, which 'compose down' may leave as a one-off run's, when it is this
# instance's: compose's one-off run of the canary service in this project. any other container of that name is left
# alone. it is removed by ID, the one just inspected.
remove_canary() {
    local _record _id _name _project _service _oneoff _rest
    _record="$(docker inspect --type container --format "${CONTAINER_FORMAT}" "${CANARY_CONTAINER}" 2>/dev/null)" \
        || return 0
    IFS='|' read -r _id _name _project _service _oneoff _rest <<< "${_record}"
    if [[ "${_project}" != "${COMPOSE_PROJECT}" || "${_service}" != canary || "${_oneoff}" != True ]]; then
        log_info "leaving the container '${CANARY_CONTAINER}' alone: it is not this instance's canary"
        return 0
    fi
    docker rm -f "${_id}" >/dev/null 2>&1
}

# inventory_query: a psql session on the instance's database, in its postgresql container, reading from standard input
inventory_query() {
    compose_in_project exec -T postgresql psql -X -q -w -A -t -v ON_ERROR_STOP=1 -U zrok2 -d zrok2
}

# verify_teardown: whether the instance is gone: no container of the compose project, the canary's included, and no
# network or volume compose created for it, each found by the project's label. the images, the candidate's among
# them, are kept, as build caches are. it fails when anything of the project remains, or when docker cannot list it.
verify_teardown() {
    local _kind _found _failed=0 _filter="label=com.docker.compose.project=${COMPOSE_PROJECT}"
    local -a _list
    for _kind in container network volume; do
        case "${_kind}" in
            container) _list=(ps -a -q) ;;
            *)         _list=("${_kind}" ls -q) ;;
        esac
        if ! _found="$(docker "${_list[@]}" --filter "${_filter}" 2>&1)"; then
            log_error "could not list the ${_kind}s of '${COMPOSE_PROJECT}', so the tear down is not shown:"
            redact_stream <<< "${_found}" >&2
            summary_line "- ${_kind}s of \`${COMPOSE_PROJECT}\` after the tear down: could not be listed"
            _failed=1
        elif [[ -n "${_found}" ]]; then
            log_error "${_kind}s of '${COMPOSE_PROJECT}' remain after the tear down:"
            redact_stream <<< "${_found}" >&2
            summary_line "- ${_kind}s of \`${COMPOSE_PROJECT}\` after the tear down: $(wc -l <<< "${_found}") remain"
            _failed=1
        else
            summary_line "- ${_kind}s of \`${COMPOSE_PROJECT}\` after the tear down: none"
        fi
    done
    if (( _failed )); then
        summary_line ""
        summary_line "**The tear down is not verified.**"
        return 1
    fi
    log_pass "no container, network or volume of '${COMPOSE_PROJECT}' remains"
}

# ============================================================
# Candidate image
# ============================================================

# the image built from the candidate, by name and, once built, by ID. the name is local: nothing is ever pulled by it.
CANDIDATE_IMAGE_NAME="localhost/zrok2-candidate"
CANDIDATE_IMAGE=""
CANDIDATE_IMAGE_ID=""

# the zrok2 services, each of which runs the candidate image. the canary runs once, as a named container, so that the
# image it ran can still be read when it has exited. the compose project's name is pinned, so that the containers it
# owns can be told by their labels.
ZROK2_SERVICES=(zrok2-init zrok2-controller zrok2-frontend zrok2-metrics-bridge canary)
COMPOSE_PROJECT="zrok2-instance"
CANARY_CONTAINER="${COMPOSE_PROJECT}-canary-candidate"

# the fields read of a container, and nothing else: ID, name, compose project, service and one-off labels, image
# reference, image ID, state and exit status
CONTAINER_FORMAT='{{.Id}}|{{.Name}}|{{index .Config.Labels "com.docker.compose.project"}}|{{index .Config.Labels "com.docker.compose.service"}}|{{index .Config.Labels "com.docker.compose.oneoff"}}|{{.Config.Image}}|{{.Image}}|{{.State.Status}}|{{.State.ExitCode}}'

# the build context: the candidate commit's files, extracted from git, which holds neither the instance's .env nor
# any other local file. removed on exit.
_build_context=""

# compose_candidate <compose arguments...>: runs docker compose in the instance directory with compose.candidate.yml
# merged last, so that every zrok2 service runs the candidate image and never pulls one
compose_candidate() {
    (cd "${COMPOSE_PROJECT_DIR}" && \
        COMPOSE_FILE="${COMPOSE_FILE}:compose.candidate.yml" ZROK2_CANDIDATE_IMAGE="${CANDIDATE_IMAGE}" \
        docker compose "$@")
}

# build_candidate: builds the candidate image once, from the candidate commit, and records its ID. it fails unless the
# image exists afterwards and carries the candidate's revision.
build_candidate() {
    CANDIDATE_IMAGE="${CANDIDATE_IMAGE_NAME}:${CANDIDATE_REVISION}"
    _build_context="$(mktemp -d)"
    git -C "${SOURCE_DIR}" archive --format=tar "${CANDIDATE_REVISION}" | tar -x -C "${_build_context}"
    log_info "building '${CANDIDATE_IMAGE}' from the files of '${CANDIDATE_REVISION}'"
    redacted docker build \
        --file "${_build_context}/docker/compose/zrok2-instance/Dockerfile.build" \
        --build-arg ZROK2_VERSION=v2.0.0-ci \
        --build-arg ZROK2_HASH="${CANDIDATE_SHORT}" \
        --label "org.opencontainers.image.revision=${CANDIDATE_REVISION}" \
        --tag "${CANDIDATE_IMAGE}" \
        "${_build_context}"
    inspect_candidate "after its build"
}

# inspect_candidate <when>: records the ID of the candidate's image, by its name, and fails unless it exists and
# carries the candidate's revision
inspect_candidate() {
    local _inspected _revision_label
    CANDIDATE_IMAGE="${CANDIDATE_IMAGE_NAME}:${CANDIDATE_REVISION}"
    if ! _inspected="$(docker image inspect --format \
            '{{.Id}}|{{index .Config.Labels "org.opencontainers.image.revision"}}' "${CANDIDATE_IMAGE}" 2>/dev/null)"; then
        log_error "the candidate image '${CANDIDATE_IMAGE}' does not exist $1"
        return 1
    fi
    IFS='|' read -r CANDIDATE_IMAGE_ID _revision_label <<< "${_inspected}"
    if [[ ! "${CANDIDATE_IMAGE_ID}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
        log_error "the candidate image '${CANDIDATE_IMAGE}' has no image ID"
        return 1
    fi
    if [[ "${_revision_label}" != "${CANDIDATE_REVISION}" ]]; then
        log_error "the candidate image '${CANDIDATE_IMAGE_ID}' carries the revision '${_revision_label}', not the candidate"
        return 1
    fi
    log_pass "candidate image '${CANDIDATE_IMAGE_ID}', built from '${CANDIDATE_REVISION}'"
    summary_line "- candidate image: \`${CANDIDATE_IMAGE}\` \`${CANDIDATE_IMAGE_ID}\`"
}

# removes the candidate's build context
remove_build_context() {
    [[ -n "${_build_context}" ]] || return 0
    rm -rf -- "${_build_context}"
}

# verify_provenance: shows which image each container of the stack ran, and the canary's, and fails unless every
# zrok2 service ran the candidate image, in the state it should be in (the services running, zrok2-init and the
# canary exited with status 0), and no other container ran a zrok2 image. for the other containers it records the
# image's ID and its registry digests, which a locally built image does not have. only the fields of CONTAINER_FORMAT
# and the digests are read; nothing else of a container or image is shown.
verify_provenance() {
    local _ids _id _record _cid _name _project _service _oneoff _ref _image _state _exit _shown_state _digests
    local _seen=" " _shown=" " _failed=0 _svc
    local -a _containers
    if ! _ids="$(compose_in_project --profile metrics --profile canary ps -a -q 2>/dev/null)"; then
        log_error "could not list the stack's containers"
        return 1
    fi
    mapfile -t _containers <<< "${_ids}"
    _containers+=("${CANARY_CONTAINER}")
    summary_line ""
    summary_line "| container | service | state | image | image ID | registry digests |"
    summary_line "| --- | --- | --- | --- | --- | --- |"
    for _id in "${_containers[@]}"; do
        [[ -n "${_id}" ]] || continue
        if ! _record="$(docker inspect --type container --format "${CONTAINER_FORMAT}" "${_id}" 2>/dev/null)"; then
            log_error "could not read which image the container '${_id}' ran"
            _failed=1
            continue
        fi
        IFS='|' read -r _cid _name _project _service _oneoff _ref _image _state _exit <<< "${_record}"
        _name="${_name#/}"
        [[ "${_shown}" != *" ${_cid} "* ]] || continue
        _shown+="${_cid} "
        _shown_state="${_state}"
        [[ "${_state}" != exited ]] || _shown_state="exited (${_exit})"
        _digests=""
        if [[ " ${ZROK2_SERVICES[*]} " == *" ${_service} "* ]]; then
            _seen+="${_service} "
            if [[ "${_image}" == "${CANDIDATE_IMAGE_ID}" ]]; then
                log_info "'${_name}' (${_service}, ${_shown_state}) ran the candidate image '${_image}'"
            else
                log_error "'${_name}' (${_service}, ${_shown_state}) ran the image '${_image}' ('${_ref}'), not the candidate '${CANDIDATE_IMAGE_ID}'"
                _failed=1
            fi
            case "${_service}" in
                zrok2-init|canary)
                    if [[ "${_state}" != exited || "${_exit}" != 0 ]]; then
                        log_error "'${_name}' (${_service}) is '${_shown_state}', not exited with status 0"
                        _failed=1
                    fi ;;
                *)
                    if [[ "${_state}" != running ]]; then
                        log_error "'${_name}' (${_service}) is '${_shown_state}', not running"
                        _failed=1
                    fi ;;
            esac
        else
            if [[ "${_ref}" == *zrok2* ]]; then
                log_error "'${_name}' (${_service}, ${_shown_state}) ran a zrok2 image, '${_ref}' ('${_image}'), which is not the candidate"
                _failed=1
            fi
            _digests="$(docker image inspect --format '{{join .RepoDigests " "}}' "${_image}" 2>/dev/null)" || _digests=""
            log_info "'${_name}' (${_service}, ${_shown_state}) ran '${_ref}', image '${_image}', registry digests '${_digests:-none}'"
        fi
        summary_line "| \`${_name}\` | ${_service} | ${_shown_state} | \`${_ref}\` | \`${_image}\` | ${_digests:-none} |"
    done
    for _svc in "${ZROK2_SERVICES[@]}"; do
        if [[ "${_seen}" != *" ${_svc} "* ]]; then
            log_error "no container of '${_svc}' was found, so the image it ran is not shown"
            _failed=1
        fi
    done
    if (( _failed )); then
        summary_line ""
        summary_line "**Provenance not established.**"
        return 1
    fi
    log_pass "every zrok2 container ran the candidate image '${CANDIDATE_IMAGE_ID}', in the state it should be in"
}

# ============================================================
# End-to-end scenarios
# ============================================================

# --scenarios runs, on a kept stack whose deployment passed, what the canary and the Python tests leave out. it runs
# the zrok2 binary of the candidate's controller container, copied out of it, as children of this script, each in an
# environment of its own under a fresh HOME:
#
#   private access  a private share in one account's environment, reached with 'zrok2 access private' from a second
#                   account's environment, delivers a unique payload exactly; released, both are gone from the
#                   controller's database
#   routing (G6)    a public share and two shares with reserved names deliver their own unique payloads exactly through
#                   the dynamic frontend
#   metrics (G5)    the traffic sent through those four shares reaches InfluxDB as xfer points tagged with that share and
#                   with the environment and account the controller's database records for it
#   recovery        with --recovery: the dynamic frontend misses a mapping change and a removal while its AMQP
#                   subscription is interrupted, and recovers both once it is restored (sc_recovery)
#
# each payload is random, so no other response can match it, and is compared whole. every share, access, reserved name
# and environment the scenarios create is released on the way out, passed or failed, and --inventory then checks that
# none remains; the scenario accounts are retained and counted, as the other tests' are. the waits are bounded by
# attempts, each a request or a probe, so that their bounds hold whatever a probe costs.

SC_WORK=""
SC_ZROK2=""
SC_RUN=""
SC_ZONE=""
SC_MATCH=""
SC_SEEN=""
SC_PAYLOAD_BYTES=262144
SC_FETCHES=4
SC_REQUEST_TIMEOUT=10
SC_READY_ATTEMPTS=60      # 1s apart: a share's or an access's readiness, and its delivery
SC_STOP_ATTEMPTS=100      # 0.2s apart: a child's exit after SIGINT
SC_METRICS_ATTEMPTS=24    # 5s apart: the usage reaching InfluxDB
SC_BROKER_ATTEMPTS=30     # 2s apart: the frontend's subscription going and coming back; it reconnects every 10s
SC_RECONCILE_ATTEMPTS=30  # 3s apart: a full reconciliation, with the interval below
SC_RECONCILE_INTERVAL=20s # the frontend's mapping_reconcile_interval for the recovery scenario alone; the default is 10m
SC_BROKER_USER="zrok2-scenario-frontend"
SC_BROKER_PASSWORD=""
SC_BROKER_BLOCKED=0
SC_FRONTEND_TOKEN=""
SC_FRONTEND_PORT=8080
declare -A SC_PID=()      # a running child's pid, by name
declare -A SC_HOME=()     # an enabled environment's HOME, by label
declare -A SC_ENV=()      # a share's environment ID, by token, as the controller's database records it
declare -A SC_ACCT=()     # a share's account ID, by token
declare -A SC_BYTES=()    # the payload bytes delivered through a share, by token
SC_NAMES=()               # '<label> <name>': the reserved names to delete
SC_ENABLED=()             # the labels of the environments to disable
SC_SHARES=()              # the tokens whose usage the metrics scenario checks, in order

# sc_poll <attempts> <interval> <command...>: runs the command until it succeeds, at most <attempts> times and
# <interval> seconds apart, and fails if it never does
sc_poll() {
    local _attempts="$1" _interval="$2" _i
    shift 2
    for (( _i = 1; _i <= _attempts; _i++ )); do
        if "$@"; then
            return 0
        fi
        (( _i == _attempts )) || sleep "${_interval}"
    done
    return 1
}

# sc_value <value>: whether a value read back from zrok2 or the stack is one of the plain tokens, names and addresses
# the scenarios substitute into a query or a pattern: lower-case letters, digits, '.', ':', '-' and '@'
sc_value() { [[ "$1" =~ ^[a-z0-9][a-z0-9.:@-]*$ ]]; }

# sc_frontend_token <value>: whether a value is a frontend token as the controller makes them (CreateToken): letters
# of either case and digits. its case is kept wherever it is used, the broker's queue names included
sc_frontend_token() { [[ "$1" =~ ^[A-Za-z0-9]+$ ]]; }

# sc_show_log <name>: the end of a child's output, redacted and prefixed
sc_show_log() {
    [[ -f "${SC_WORK}/$1.log" ]] || return 0
    log_info "the end of '$1''s output:"
    tail -n 40 "${SC_WORK}/$1.log" | redact_stream >&2 || true
}

# sc_start <name> <label> <zrok2 arguments...>: starts the candidate's zrok2 in the label's environment as a child of
# this script, with its output in <work>/<name>.log. without job control bash starts it with SIGINT ignored, so the
# subshell restores SIGINT before the exec; sc_stop relies on it.
sc_start() {
    local _name="$1" _home="${SC_HOME[$2]}"
    shift 2
    # the log exists before the child does, which opens it itself
    : > "${SC_WORK}/${_name}.log"
    ( trap - INT; HOME="${_home}" exec "${SC_ZROK2}" "$@" ) < /dev/null > "${SC_WORK}/${_name}.log" 2>&1 &
    SC_PID[${_name}]=$!
}

sc_exited() { ! kill -0 "$1" 2>/dev/null; }

# sc_stop <name>: asks a child to stop with SIGINT, as a user would, so that it releases what it created. a child still
# running after SC_STOP_ATTEMPTS is killed, which fails, as does an exit status other than 0 or 130, SIGINT's
sc_stop() {
    local _name="$1" _pid="${SC_PID[$1]:-}" _status=0
    [[ -n "${_pid}" ]] || return 0
    kill -INT "${_pid}" 2>/dev/null || true
    if ! sc_poll "${SC_STOP_ATTEMPTS}" 0.2 sc_exited "${_pid}"; then
        kill -KILL "${_pid}" 2>/dev/null || true
        wait "${_pid}" 2>/dev/null || true
        unset "SC_PID[${_name}]"
        sc_show_log "${_name}"
        log_error "'${_name}' did not stop within its bound after SIGINT and was killed"
        return 1
    fi
    wait "${_pid}" 2>/dev/null || _status=$?
    unset "SC_PID[${_name}]"
    if (( _status != 0 && _status != 130 )); then
        sc_show_log "${_name}"
        log_error "'${_name}' exited with status ${_status} when stopped"
        return 1
    fi
}

# sc_await <name> <pattern> [<group>]: waits until the child's output matches the extended regular expression, and
# sets SC_MATCH to the group given, by default the first. it fails when the child exits first, and when the value is
# not plain (sc_value).
sc_await() {
    local _name="$1" _re="$2" _group="${3:-1}" _i _text
    for (( _i = 1; _i <= SC_READY_ATTEMPTS; _i++ )); do
        _text="$(<"${SC_WORK}/${_name}.log")"
        if [[ "${_text}" =~ ${_re} ]]; then
            SC_MATCH="${BASH_REMATCH[_group]}"
            sc_value "${SC_MATCH#http://}" && return 0
            sc_show_log "${_name}"
            log_error "'${_name}' reported a value that is not a plain token, name or address"
            return 1
        fi
        if sc_exited "${SC_PID[${_name}]}"; then
            sc_show_log "${_name}"
            log_error "'${_name}' exited before it was ready"
            return 1
        fi
        sleep 1
    done
    sc_show_log "${_name}"
    log_error "'${_name}' was not ready after ${SC_READY_ATTEMPTS} attempts"
    return 1
}

# sc_zrok2 <name> <label> <zrok2 arguments...>: runs the candidate's zrok2 once in the label's environment, with its
# output in <work>/<name>.log, which is shown, redacted, when it fails
sc_zrok2() {
    local _name="$1" _home="${SC_HOME[$2]}" _status=0
    shift 2
    HOME="${_home}" "${SC_ZROK2}" "$@" < /dev/null > "${SC_WORK}/${_name}.log" 2>&1 || _status=$?
    if (( _status )); then
        sc_show_log "${_name}"
        log_error "'zrok2 $1 $2' (${_name}) failed with status ${_status}"
        return 1
    fi
}

# sc_account <label>: creates a scenario account with the admin token and enables an environment for it under a
# fresh HOME. the account's password and token are credentials, registered before anything uses them; the token is
# never written anywhere but the environment.
sc_account() {
    local _label="$1" _home="${SC_WORK}/home-$1" _email _password _token _status=0
    _email="scenario-${SC_RUN}-$1@zrok.internal"
    mkdir -p "${_home}"
    SC_HOME[${_label}]="${_home}"
    # shellcheck disable=SC2119
    _password="$(generate_password)"
    register_secret "${_password}"
    _token="$(HOME="${_home}" ZROK2_ADMIN_TOKEN="${ZROK2_ADMIN_TOKEN}" "${SC_ZROK2}" admin create account \
        "${_email}" "${_password}" 2> "${SC_WORK}/account-$1.log" < /dev/null)" || _status=$?
    _token="$(tail -n 1 <<< "${_token}")"
    _token="${_token//[[:space:]]/}"
    register_secret "${_token}"
    if (( _status )) || [[ -z "${_token}" ]]; then
        sc_show_log "account-$1"
        log_error "could not create the scenario account '${_email}' (exit ${_status})"
        return 1
    fi
    if ! HOME="${_home}" "${SC_ZROK2}" enable "${_token}" --description "zrok2 scenario ${_label}" \
            < /dev/null > "${SC_WORK}/enable-$1.log" 2>&1; then
        sc_show_log "enable-$1"
        log_error "could not enable an environment for '${_email}'"
        return 1
    fi
    SC_ENABLED+=("${_label}")
    log_pass "account '${_email}' enabled an environment"
}

# sc_payload <name>: a fresh payload of SC_PAYLOAD_BYTES random bytes, <work>/<name>/payload, which the share of that
# name serves; SC_DIGEST holds its SHA-256
SC_DIGEST=""
sc_payload() {
    mkdir -p "${SC_WORK}/$1"
    head -c "${SC_PAYLOAD_BYTES}" /dev/urandom > "${SC_WORK}/$1/payload"
    SC_DIGEST="$(sha256sum < "${SC_WORK}/$1/payload")"
}

# sc_get <url> [<resolve>]: one GET, its body in <work>/body; prints the HTTP status, 000 when there was no answer.
# <resolve> pins a frontend host name to the loopback address, as curl's --resolve does, so that no DNS is needed.
sc_get() {
    local -a _resolve=()
    [[ -z "${2:-}" ]] || _resolve=(--resolve "$2")
    rm -f "${SC_WORK}/body"
    curl --silent --max-time "${SC_REQUEST_TIMEOUT}" "${_resolve[@]}" --output "${SC_WORK}/body" \
        --write-out '%{http_code}' "$1" 2>/dev/null || true
}

# sc_delivers <url> <resolve> <digest>: whether one GET answers 200 with exactly the payload of that digest; otherwise
# SC_SEEN says what it answered
sc_delivers() {
    local _status
    _status="$(sc_get "$1" "$2")"
    if [[ "${_status}" == 200 && -f "${SC_WORK}/body" && "$(sha256sum < "${SC_WORK}/body")" == "$3" ]]; then
        return 0
    fi
    if [[ -f "${SC_WORK}/body" ]]; then
        SC_SEEN="status ${_status} with $(wc -c < "${SC_WORK}/body" | tr -d ' ') bytes that are not the payload"
    else
        SC_SEEN="status ${_status} with no body"
    fi
    return 1
}

# sc_deliver <what> <url> <resolve> <payload name> <token>: waits until the url delivers the payload exactly, then
# fetches it until SC_FETCHES deliveries, each exact, have passed through the share, and counts their bytes for it
sc_deliver() {
    local _what="$1" _url="$2" _resolve="$3" _token="$5" _digest _i
    _digest="$(sha256sum < "${SC_WORK}/$4/payload")"
    SC_SEEN="nothing"
    if ! sc_poll "${SC_READY_ATTEMPTS}" 1 sc_delivers "${_url}" "${_resolve}" "${_digest}"; then
        log_error "${_what}: '${_url}' answered ${SC_SEEN}, not the payload, through ${SC_READY_ATTEMPTS} attempts"
        return 1
    fi
    for (( _i = 2; _i <= SC_FETCHES; _i++ )); do
        if ! sc_delivers "${_url}" "${_resolve}" "${_digest}"; then
            log_error "${_what}: '${_url}' delivered the payload, then answered ${SC_SEEN}"
            return 1
        fi
    done
    SC_BYTES[${_token}]=$(( ${SC_BYTES[${_token}]:-0} + SC_FETCHES * SC_PAYLOAD_BYTES ))
    log_pass "${_what}: '${_url}' delivered its ${SC_PAYLOAD_BYTES}-byte payload exactly, ${SC_FETCHES} times"
}

# the scenarios' read-only queries, in SQL that PostgreSQL and sqlite share. each prints one row per match, beginning
# 'scenario|'. the value each substitutes has passed sc_value, so it cannot carry SQL.
sc_share_sql() {
    printf "select 'scenario', 'share', s.token, case when s.deleted then 'released' else 'live' end, s.environment_id, e.account_id from shares s join environments e on e.id = s.environment_id where s.token = '%s';\n" "$1"
}
sc_mapping_sql() {
    printf "select 'scenario', 'mapping', m.name, m.share_token from frontend_mappings m where m.name = '%s';\n" "$1"
}
sc_access_sql() {
    printf "select 'scenario', 'access', a.email, count(f.id) from accounts a join environments e on e.account_id = a.id join frontends f on f.environment_id = e.id where a.email = '%s' and not f.deleted group by a.email;\n" "$1"
}

# sc_query <statements>: runs them in a read-only session of the controller's database, as the inventory does, and
# sets SC_ROWS to the rows beginning 'scenario|'. a failed session fails, showing what it printed.
SC_ROWS=""
sc_query() {
    local _output _status=0
    _output="$({ printf 'set default_transaction_read_only = on;\n'; printf '%s' "$1"; } | inventory_query 2>&1)" \
        || _status=$?
    if (( _status )); then
        log_error "the controller's database could not be read (exit ${_status}):"
        redact_stream <<< "${_output}" >&2 || true
        return 1
    fi
    SC_ROWS="$(grep '^scenario|' <<< "${_output}" || true)"
}

# sc_share_state <token> <live|released>: fails unless the controller's database holds the share in that state, and
# records the environment and account it belongs to
sc_share_state() {
    local _token="$1" _want="$2" _kind _found _state _env _acct
    sc_value "${_token}" || { log_error "'${_token}' is not a share token"; return 1; }
    sc_query "$(sc_share_sql "${_token}")" || return 1
    IFS='|' read -r _ _kind _found _state _env _acct <<< "${SC_ROWS}"
    if [[ "${_kind}" != share || "${_found}" != "${_token}" || ! "${_env}" =~ ^[0-9]+$ || ! "${_acct}" =~ ^[0-9]+$ ]]; then
        log_error "the controller's database has no share '${_token}'"
        return 1
    fi
    if [[ "${_state}" != "${_want}" ]]; then
        log_error "the controller's database holds the share '${_token}' as '${_state}', not '${_want}'"
        return 1
    fi
    SC_ENV[${_token}]="${_env}"
    SC_ACCT[${_token}]="${_acct}"
}

# sc_accesses <label> <count>: fails unless the label's account holds that many live accesses
sc_accesses() {
    local _email="scenario-${SC_RUN}-$1@zrok.internal" _count=0 _row
    sc_query "$(sc_access_sql "${_email}")" || return 1
    while IFS= read -r _row; do
        if [[ "${_row}" =~ ^scenario[|]access[|][^|]+[|]([0-9]+)$ ]]; then
            _count="${BASH_REMATCH[1]}"
        fi
    done <<< "${SC_ROWS}"
    if [[ "${_count}" != "$2" ]]; then
        log_error "the controller's database holds ${_count} live accesses of '${_email}', not $2"
        return 1
    fi
}

# sc_mapping <host>: sets SC_MATCH to the share token the controller maps the frontend host name to
sc_mapping() {
    local _kind _name _token
    sc_value "$1" || { log_error "'$1' is not a host name"; return 1; }
    sc_query "$(sc_mapping_sql "$1")" || return 1
    IFS='|' read -r _ _kind _name _token <<< "${SC_ROWS}"
    if [[ "${_kind}" != mapping || "${_name}" != "$1" ]] || ! sc_value "${_token}"; then
        log_error "the controller maps no share to '$1'"
        return 1
    fi
    SC_MATCH="${_token}"
}

# sc_public <name> <label> <payload name> [<reserved name>]: starts a public share of the payload's directory with the
# web backend, by default under a name the controller allocates, which is its token, and waits for its endpoint. sets
# SC_HOST to the endpoint's host name and SC_TOKEN to the share's token, read from the controller's mapping.
SC_HOST=""
SC_TOKEN=""
sc_public() {
    local _name="$1" _label="$2" _dir="${SC_WORK}/$3" _reserved="${4:-}"
    local -a _select=()
    [[ -z "${_reserved}" ]] || _select=(--name-selection "public:${_reserved}")
    sc_start "${_name}" "${_label}" share public "${_dir}" --backend-mode web "${_select[@]}" --headless
    # the endpoints follow a line break, which a JSON log line shows as '\n'
    sc_await "${_name}" 'following endpoints:(\\n|[[:space:]])+([a-z0-9][a-z0-9.-]*)' 2 || return 1
    SC_HOST="${SC_MATCH}"
    if [[ -n "${_reserved}" && "${SC_HOST}" != "${_reserved}.${SC_ZONE}" ]] \
            || [[ -z "${_reserved}" && "${SC_HOST#*.}" != "${SC_ZONE}" ]]; then
        sc_show_log "${_name}"
        log_error "'${_name}' reports the endpoint '${SC_HOST}', not one in '${SC_ZONE}'${_reserved:+ named '${_reserved}'}"
        return 1
    fi
    sc_mapping "${SC_HOST}" || return 1
    SC_TOKEN="${SC_MATCH}"
    if [[ -z "${_reserved}" && "${SC_TOKEN}" != "${SC_HOST%%.*}" ]]; then
        log_error "the allocated name '${SC_HOST}' maps to '${SC_TOKEN}', not the share it names"
        return 1
    fi
    sc_share_state "${SC_TOKEN}" live
}

# ---- private access ----------------------------------------------------------

# sc_private_access: a private share in the owner's environment, accessed from the accessor's, which belongs to
# another account. the share keeps the default closed permission mode and grants access to the accessor's account
# alone. the access is a real one: 'zrok2 access private' on a loopback port, through the OpenZiti network.
sc_private_access() {
    local _token _endpoint
    log_section "Scenario: private access"
    sc_payload private
    sc_start private-share owner share private "${SC_WORK}/private" --backend-mode web \
        --access-grant "scenario-${SC_RUN}-accessor@zrok.internal" --headless
    sc_await private-share 'zrok2 access private ([a-z0-9]+)' || return 1
    _token="${SC_MATCH}"
    sc_share_state "${_token}" live || return 1
    SC_SHARES+=("${_token}")
    sc_start private-access accessor access private "${_token}" --auto --headless
    sc_await private-access 'following endpoint: (http://127[.]0[.]0[.]1:[0-9]+)' || return 1
    _endpoint="${SC_MATCH}"
    sc_accesses accessor 1 || return 1
    sc_deliver "private access" "${_endpoint}/payload" "" private "${_token}" || return 1
    sc_stop private-access || return 1
    sc_stop private-share || return 1
    sc_accesses accessor 0 || return 1
    sc_share_state "${_token}" released || return 1
    log_pass "private access: the share '${_token}' and its access are released, no longer live in the controller's database"
    summary_line "- private access: share \`${_token}\` delivered its payload exactly to a second account's access; both released"
}

# ---- routing -----------------------------------------------------------------

# sc_routing: a public share under its allocated name and two under reserved names, each with a payload of its own,
# through the dynamic frontend. the shares stay up for the metrics and recovery scenarios.
SC_NAMED_HOST=""
SC_RETIRED_HOST=""
sc_routing() {
    local _name
    log_section "Scenario: public and named routing"
    sc_payload public
    sc_public public-share owner public || return 1
    SC_SHARES+=("${SC_TOKEN}")
    sc_deliver "public share" "http://${SC_HOST}:${SC_FRONTEND_PORT}/payload" "${SC_HOST}:${SC_FRONTEND_PORT}:127.0.0.1" \
        public "${SC_TOKEN}" || return 1
    for _name in named retired; do
        sc_zrok2 "create-name-${_name}" owner create name "scenario-${SC_RUN}-${_name}" || return 1
        SC_NAMES+=("owner scenario-${SC_RUN}-${_name}")
        sc_payload "${_name}"
        sc_public "${_name}-share" owner "${_name}" "scenario-${SC_RUN}-${_name}" || return 1
        SC_SHARES+=("${SC_TOKEN}")
        sc_deliver "named share" "http://${SC_HOST}:${SC_FRONTEND_PORT}/payload" "${SC_HOST}:${SC_FRONTEND_PORT}:127.0.0.1" \
            "${_name}" "${SC_TOKEN}" || return 1
        if [[ "${_name}" == named ]]; then SC_NAMED_HOST="${SC_HOST}"; else SC_RETIRED_HOST="${SC_HOST}"; fi
    done
    summary_line "- routing: one public and two named shares each delivered their own payload exactly through the dynamic frontend"
}

# ---- metrics -----------------------------------------------------------------

# sc_flux <token>: the InfluxDB query for one share's transfers: every xfer point tagged with the share, summed by
# share, namespace, environment and account, rx and tx together. the hour covers the life of a disposable stack; the
# share, created by this run, is what makes them fresh, and points of any other share do not match it.
sc_flux() {
    printf 'from(bucket: "zrok2") |> range(start: -1h) |> filter(fn: (r) => r._measurement == "xfer" and r.share == "%s") |> group(columns: ["share", "namespace", "envId", "acctId"]) |> sum() |> keep(columns: ["share", "namespace", "envId", "acctId", "_value"])' "$1"
}

# sc_attributed <token>: whether InfluxDB holds at least half the payload bytes delivered through the share in each
# namespace, the frontend's side and the backend's, each counting its rx and tx together, and every point of it tagged
# with the environment and account the controller's database records for the share. transport counts include framing
# and headers, so they are not compared with the payload exactly. rows of any other share count for nothing. returns
# 2 for usage attributed elsewhere, which no later write can undo; SC_SEEN says what it found.
sc_attributed() {
    local _token="$1" _out _status=0 _line _i _share _ns _env _acct _value _need _backend=0 _frontend=0 _other=0
    local -a _cols=() _fields
    _out="$(compose_in_project exec -T influxdb influx query "$(sc_flux "${_token}")" --org zrok2 \
        --token "${ZROK2_INFLUX_TOKEN:-}" --raw 2>&1)" || _status=$?
    if (( _status )); then
        SC_SEEN="a failed query (exit ${_status})"
        return 1
    fi
    while IFS= read -r _line; do
        _line="${_line%$'\r'}"
        [[ -n "${_line}" && "${_line}" != '#'* ]] || continue
        IFS=',' read -ra _fields <<< "${_line}"
        if [[ ",${_line}," == *,_value,* ]]; then
            _cols=("${_fields[@]}")
            continue
        fi
        (( ${#_cols[@]} )) || continue
        _share="" _ns="" _env="" _acct="" _value=""
        for _i in "${!_cols[@]}"; do
            case "${_cols[_i]}" in
                share)     _share="${_fields[_i]:-}" ;;
                namespace) _ns="${_fields[_i]:-}" ;;
                envId)     _env="${_fields[_i]:-}" ;;
                acctId)    _acct="${_fields[_i]:-}" ;;
                _value)    _value="${_fields[_i]:-}" ;;
            esac
        done
        if [[ "${_share}" != "${_token}" || ! "${_value}" =~ ^[0-9]+$ ]]; then
            _other=$(( _other + 1 ))
            continue
        fi
        if [[ "${_env}" != "${SC_ENV[${_token}]}" || "${_acct}" != "${SC_ACCT[${_token}]}" ]]; then
            SC_SEEN="${_ns} usage attributed to environment '${_env}' and account '${_acct}', not the share's environment '${SC_ENV[${_token}]}' and account '${SC_ACCT[${_token}]}'"
            return 2
        fi
        case "${_ns}" in
            backend)  _backend=$(( _backend + _value )) ;;
            frontend) _frontend=$(( _frontend + _value )) ;;
        esac
    done <<< "${_out}"
    _need=$(( ${SC_BYTES[${_token}]:-0} / 2 ))
    SC_SEEN="backend ${_backend} and frontend ${_frontend} bytes, for at least ${_need} each"
    (( _other == 0 )) || SC_SEEN+=", and ${_other} rows that are not this share's"
    (( _need > 0 && _backend >= _need && _frontend >= _need ))
}

# sc_metrics: each share's usage reaches InfluxDB, attributed to the share's own environment and account
sc_metrics() {
    local _token _i _status _pending
    log_section "Scenario: metrics attribution"
    summary_line ""
    summary_line "| share | environment | account | payload bytes delivered | usage |"
    summary_line "| --- | --- | --- | --- | --- |"
    for _token in "${SC_SHARES[@]}"; do
        _pending=1
        for (( _i = 1; _i <= SC_METRICS_ATTEMPTS; _i++ )); do
            _status=0
            sc_attributed "${_token}" || _status=$?
            if (( _status == 0 )); then
                _pending=0
                break
            fi
            if (( _status == 2 )); then
                log_error "metrics: share '${_token}': ${SC_SEEN}"
                summary_line "| \`${_token}\` | ${SC_ENV[${_token}]} | ${SC_ACCT[${_token}]} | ${SC_BYTES[${_token}]:-0} | misattributed |"
                return 1
            fi
            (( _i == SC_METRICS_ATTEMPTS )) || sleep 5
        done
        if (( _pending )); then
            log_error "metrics: share '${_token}': after ${SC_METRICS_ATTEMPTS} attempts InfluxDB holds ${SC_SEEN}"
            summary_line "| \`${_token}\` | ${SC_ENV[${_token}]} | ${SC_ACCT[${_token}]} | ${SC_BYTES[${_token}]:-0} | not found |"
            return 1
        fi
        log_pass "metrics: share '${_token}' (environment '${SC_ENV[${_token}]}', account '${SC_ACCT[${_token}]}'): ${SC_SEEN}"
        summary_line "| \`${_token}\` | ${SC_ENV[${_token}]} | ${SC_ACCT[${_token}]} | ${SC_BYTES[${_token}]} | ${SC_SEEN} |"
    done
}

# ---- recovery ----------------------------------------------------------------

# the recovery scenario, run with --recovery alone because it reconfigures and interrupts the dynamic frontend. the
# frontend learns mappings from the controller's AMQP publications, a delta pull and a full reconciliation
# (docs/current/dynamic-proxy-mappings.md). only the reconciliation can recover a removal published while its
# subscription was down. so the scenario:
#
#   1. points the frontend at a broker user of its own, which the broker can refuse without touching the connections
#      of the controller, its publisher included, and shortens its reconciliation interval to SC_RECONCILE_INTERVAL,
#      in the stack's frontend configuration alone; the frontend restarts once, to read it
#   2. interrupts the subscription: clears the user's permissions and closes its connection, which deletes the
#      frontend's exclusive queue. it is confirmed at the broker (no queue, no connection) and in the frontend's log
#      (a refused reconnection)
#   3. moves the reserved name 'named' to a new share with a new payload, and retires 'retired' by releasing its share;
#      the controller publishes both while no queue of the frontend's exists to receive them
#   4. restores the permissions; the frontend reconnects on its own
#   5. requires, from the same frontend process, the new payload under the moved name, and from its log the full
#      reconciliation's own drop of the retired name. a stopped backend would answer with an error too, so the
#      retired name's answer must also be the frontend's not-found for an unknown host, naming the host and not the
#      retired share
#
# the broker user and the configuration are left as they are: the frontend keeps its subscription, and the stack is
# torn down after the inventory.

# sc_broker <rabbitmqctl arguments...>: runs rabbitmqctl in the stack's broker, its output in SC_BROKER_OUT
SC_BROKER_OUT=""
sc_broker() {
    local _status=0
    SC_BROKER_OUT="$(compose_in_project exec -T rabbitmq rabbitmqctl "$@" 2>&1)" || _status=$?
    if (( _status )); then
        log_error "rabbitmqctl $1 failed (exit ${_status}):"
        redact_stream <<< "${SC_BROKER_OUT}" >&2 || true
    fi
    return "${_status}"
}

# sc_subscription <up|down>: whether the frontend's subscription is up at the broker, a queue of the frontend's with a
# consumer and a connection of the scenario's user, or down, neither of them; SC_SEEN says what the broker holds
sc_subscription() {
    local _line _queues=0 _consumers=0 _connections=0
    local _queue="^frontend-${SC_FRONTEND_TOKEN}-[^[:space:]]+[[:space:]]+([0-9]+)[[:space:]]*$"
    sc_broker -q list_queues name consumers || return 1
    while IFS= read -r _line; do
        if [[ "${_line}" =~ ${_queue} ]]; then
            _queues=$(( _queues + 1 ))
            _consumers=$(( _consumers + BASH_REMATCH[1] ))
        fi
    done <<< "${SC_BROKER_OUT}"
    sc_broker -q list_connections user || return 1
    while IFS= read -r _line; do
        if [[ "${_line%%[[:space:]]*}" == "${SC_BROKER_USER}" ]]; then
            _connections=$(( _connections + 1 ))
        fi
    done <<< "${SC_BROKER_OUT}"
    SC_SEEN="${_queues} queues of the frontend's with ${_consumers} consumers, and ${_connections} connections of '${SC_BROKER_USER}'"
    case "$1" in
        up)   (( _queues >= 1 && _consumers >= 1 && _connections >= 1 )) ;;
        down) (( _queues == 0 && _connections == 0 )) ;;
    esac
}

# sc_close_subscription: closes every connection of the scenario's user, the frontend's subscription
sc_close_subscription() {
    local _line _closed=0 _re="^${SC_BROKER_USER}[[:space:]]+(<[^>[:space:]]+>)[[:space:]]*$"
    sc_broker -q list_connections user pid || return 1
    while IFS= read -r _line; do
        if [[ "${_line}" =~ ${_re} ]]; then
            sc_broker close_connection "${BASH_REMATCH[1]}" "zrok2 scenario: interrupting the dynamic frontend's subscription" \
                || return 1
            _closed=$(( _closed + 1 ))
        fi
    done <<< "${SC_BROKER_OUT}"
    if (( _closed == 0 )); then
        log_error "'${SC_BROKER_USER}' has no connection to close"
        return 1
    fi
}

# the frontend's log, as compose keeps it across the restart; sc_log_mark sets SC_MARK to its length, and
# sc_logged <mark> <text> is whether a line after the mark holds the text
SC_MARK=0
sc_frontend_log() { compose_in_project logs --no-log-prefix zrok2-frontend 2>/dev/null || true; }
sc_log_mark() { SC_MARK="$(sc_frontend_log | wc -l | tr -d ' ')"; }
sc_logged() {
    local _log
    _log="$(sc_frontend_log | tail -n "+$(( $1 + 1 ))")"
    grep -qF -- "$2" <<< "${_log}"
}

# sc_process <service>: prints the ID, main pid and start time of the service's container, to show that the same
# process ran throughout
sc_process() {
    local _id
    _id="$(compose_in_project ps -q "$1" 2>/dev/null)" || return 1
    [[ -n "${_id}" && "${_id}" != *[[:space:]]* ]] || return 1
    docker inspect --type container --format '{{.Id}}|{{.State.Pid}}|{{.State.StartedAt}}' "${_id}" 2>/dev/null
}

# sc_patch_frontend: points the frontend configuration zrok2-init wrote at the scenario's broker user, and sets its
# reconciliation interval, through the controller's container, which mounts the configuration writable. the password
# travels on standard input. prints the frontend's token.
sc_patch_frontend() {
    compose_in_project exec -T zrok2-controller sh -c '
        set -e
        f=/var/lib/zrok2/config/frontend.yaml
        IFS= read -r password
        sed -i "s|^  url: amqp://.*|  url: amqp://$1:${password}@rabbitmq:5672|" "$f"
        grep -q "^mapping_reconcile_interval:" "$f" || sed -i "/^amqp_subscriber:/i mapping_reconcile_interval: $2" "$f"
        grep -q "^  url: amqp://$1:" "$f"
        grep -q "^mapping_reconcile_interval: $2\$" "$f"
        sed -n "s/^frontend_token: *//p" "$f"
    ' sh "${SC_BROKER_USER}" "${SC_RECONCILE_INTERVAL}" <<< "${SC_BROKER_PASSWORD}" 2> "${SC_WORK}/patch-frontend.log"
}

# sc_reconciled <interrupted mark> <resubscribed mark> <host> <token>: whether the frontend's log shows the full
# reconciliation dropping the retired host's mapping since the interruption, before or after the restore, and a
# reconciliation since the frontend's resubscription was confirmed
sc_reconciled() {
    sc_logged "$1" "reconcile dropped mapping '$3' ('$4' -> none)" && sc_logged "$2" "reconciled '"
}

sc_recovery() {
    local _named_token _retired_token _new_token _interrupted _restored _resubscribed _frontend _controller _status _control
    local _port="${SC_FRONTEND_PORT}"
    log_section "Scenario: dynamic frontend recovery"
    _named_token="$(sc_mapping "${SC_NAMED_HOST}" && printf '%s' "${SC_MATCH}")" || return 1
    _retired_token="$(sc_mapping "${SC_RETIRED_HOST}" && printf '%s' "${SC_MATCH}")" || return 1

    # 1. the frontend's own broker user, and its reconciliation interval
    SC_BROKER_PASSWORD="$(generate_password | tr '+/=' 'xyz')"
    register_secret "${SC_BROKER_PASSWORD}"
    sc_broker add_user "${SC_BROKER_USER}" "${SC_BROKER_PASSWORD}" || return 1
    sc_broker set_permissions -p / "${SC_BROKER_USER}" '.*' '.*' '.*' || return 1
    if ! SC_FRONTEND_TOKEN="$(sc_patch_frontend)"; then
        log_error "could not reconfigure the frontend's subscription:"
        redact_stream < "${SC_WORK}/patch-frontend.log" >&2 || true
        return 1
    fi
    if ! sc_frontend_token "${SC_FRONTEND_TOKEN}"; then
        log_error "the frontend configuration names no plain frontend token"
        return 1
    fi
    sc_log_mark
    redacted compose_in_project restart zrok2-frontend || return 1
    if ! sc_poll "${SC_BROKER_ATTEMPTS}" 2 sc_subscription up; then
        log_error "recovery: the restarted frontend did not subscribe as '${SC_BROKER_USER}': ${SC_SEEN}"
        return 1
    fi
    if ! sc_poll "${SC_READY_ATTEMPTS}" 1 sc_logged "${SC_MARK}" "retrieved '"; then
        log_error "recovery: the restarted frontend did not load its mappings"
        return 1
    fi
    log_pass "recovery: the frontend subscribes as '${SC_BROKER_USER}' and reconciles every ${SC_RECONCILE_INTERVAL}"
    sc_deliver "recovery: before, the name to move" "http://${SC_NAMED_HOST}:${_port}/payload" \
        "${SC_NAMED_HOST}:${_port}:127.0.0.1" named "${_named_token}" || return 1
    sc_deliver "recovery: before, the name to retire" "http://${SC_RETIRED_HOST}:${_port}/payload" \
        "${SC_RETIRED_HOST}:${_port}:127.0.0.1" retired "${_retired_token}" || return 1
    _frontend="$(sc_process zrok2-frontend)" || { log_error "recovery: the frontend's container cannot be read"; return 1; }
    _controller="$(sc_process zrok2-controller)" || { log_error "recovery: the controller's container cannot be read"; return 1; }

    # 2. the interruption
    sc_log_mark
    _interrupted="${SC_MARK}"
    sc_broker clear_permissions -p / "${SC_BROKER_USER}" || return 1
    SC_BROKER_BLOCKED=1
    sc_close_subscription || return 1
    if ! sc_poll "${SC_BROKER_ATTEMPTS}" 2 sc_subscription down; then
        log_error "recovery: the interruption is not confirmed: the broker holds ${SC_SEEN}"
        return 1
    fi
    if ! sc_poll "${SC_BROKER_ATTEMPTS}" 2 sc_logged "${_interrupted}" "failed to connect to amqp broker"; then
        log_error "recovery: the interruption is not confirmed: the frontend logged no refused reconnection"
        return 1
    fi
    log_pass "recovery: the frontend's subscription is interrupted: ${SC_SEEN}; its reconnection is refused"

    # 3. the changes, published while the frontend has no queue
    sc_stop named-share || return 1
    sc_payload replacement
    sc_public replacement-share owner replacement "scenario-${SC_RUN}-named" || return 1
    _new_token="${SC_TOKEN}"
    sc_stop retired-share || return 1
    sc_query "$(sc_mapping_sql "${SC_RETIRED_HOST}")" || return 1
    if [[ -n "${SC_ROWS}" ]]; then
        log_error "recovery: the controller still maps '${SC_RETIRED_HOST}' after its share was released"
        return 1
    fi
    # a refused reconnection may show for a moment as a connection, so this is polled too; a restored subscription
    # stays up
    if ! sc_poll 5 1 sc_subscription down; then
        log_error "recovery: the subscription came back during the changes: the broker holds ${SC_SEEN}"
        return 1
    fi
    log_pass "recovery: '${SC_NAMED_HOST}' moved from '${_named_token}' to '${_new_token}', and '${SC_RETIRED_HOST}' retired, with the subscription down"
    _status="$(sc_get "http://${SC_RETIRED_HOST}:${_port}/payload" "${SC_RETIRED_HOST}:${_port}:127.0.0.1")"
    if [[ "${_status}" == 404 ]] && grep -qF -- "${_retired_token}" "${SC_WORK}/body" 2>/dev/null; then
        log_info "recovery: meanwhile the frontend still maps '${SC_RETIRED_HOST}' to the released share '${_retired_token}'"
    else
        log_info "recovery: meanwhile '${SC_RETIRED_HOST}' answers ${_status}, not the stale mapping; a reconciliation may already have run"
    fi

    # 4. the restore
    sc_log_mark
    _restored="${SC_MARK}"
    sc_broker set_permissions -p / "${SC_BROKER_USER}" '.*' '.*' '.*' || return 1
    SC_BROKER_BLOCKED=0
    if ! sc_poll "${SC_BROKER_ATTEMPTS}" 2 sc_subscription up; then
        log_error "recovery: the frontend did not resubscribe: the broker holds ${SC_SEEN}"
        return 1
    fi
    if ! sc_poll "${SC_BROKER_ATTEMPTS}" 2 sc_logged "${_restored}" "connected to amqp broker"; then
        log_error "recovery: the frontend logged no reconnection"
        return 1
    fi
    log_pass "recovery: the subscription is restored: ${SC_SEEN}"
    sc_log_mark
    _resubscribed="${SC_MARK}"

    # 5. the recovery, from the same frontend process
    if ! sc_poll "${SC_RECONCILE_ATTEMPTS}" 3 sc_reconciled "${_interrupted}" "${_resubscribed}" "${SC_RETIRED_HOST}" "${_retired_token}"; then
        log_error "recovery: the frontend's log shows no full reconciliation dropping '${SC_RETIRED_HOST}' ('${_retired_token}'), or none since the resubscription"
        return 1
    fi
    if sc_logged "${_interrupted}" "removed mapping: '${SC_RETIRED_HOST}'"; then
        log_error "recovery: the frontend received the removal of '${SC_RETIRED_HOST}' over AMQP, so the interruption did not hold"
        return 1
    fi
    log_pass "recovery: the full reconciliation dropped the stale mapping '${SC_RETIRED_HOST}' ('${_retired_token}')"
    sc_deliver "recovery: the moved name" "http://${SC_NAMED_HOST}:${_port}/payload" "${SC_NAMED_HOST}:${_port}:127.0.0.1" \
        replacement "${_new_token}" || return 1
    _control="scenario-${SC_RUN}-unmapped.${SC_ZONE}"
    _status="$(sc_get "http://${_control}:${_port}/payload" "${_control}:${_port}:127.0.0.1")"
    if [[ "${_status}" != 404 ]] || ! grep -qF -- "${_control}" "${SC_WORK}/body" 2>/dev/null; then
        log_error "recovery: a host the frontend never mapped answers ${_status}, not its not-found for that host"
        return 1
    fi
    _status="$(sc_get "http://${SC_RETIRED_HOST}:${_port}/payload" "${SC_RETIRED_HOST}:${_port}:127.0.0.1")"
    if [[ "${_status}" != 404 ]] || ! grep -qF -- "${SC_RETIRED_HOST}" "${SC_WORK}/body" 2>/dev/null \
            || grep -qF -- "${_retired_token}" "${SC_WORK}/body" 2>/dev/null; then
        log_error "recovery: the retired '${SC_RETIRED_HOST}' answers ${_status}, not the frontend's not-found for an unknown host"
        return 1
    fi
    log_pass "recovery: the retired '${SC_RETIRED_HOST}' answers as a host the frontend never mapped"
    if [[ "$(sc_process zrok2-frontend)" != "${_frontend}" || "$(sc_process zrok2-controller)" != "${_controller}" ]]; then
        log_error "recovery: the frontend's or the controller's process changed during the scenario"
        return 1
    fi
    log_pass "recovery: the same frontend and controller processes ran throughout"
    summary_line "- recovery: with the frontend's subscription interrupted, '${SC_NAMED_HOST}' moved to a new share and '${SC_RETIRED_HOST}' retired; the frontend's full reconciliation, not AMQP, dropped the retired name, and after the restore the same frontend served the new payload under the moved name"
}

# ---- the run -----------------------------------------------------------------

# sc_prepare: the zrok2 binary the candidate's controller container runs, copied out of it, after the container is
# shown to run the candidate image and the binary to report the candidate's identity
sc_prepare() {
    local _id _record _cid _name _project _service _oneoff _ref _image _state _exit _identity
    inspect_candidate "on this host" || return 1
    if ! _id="$(compose_in_project ps -q zrok2-controller 2>/dev/null)" || [[ -z "${_id}" || "${_id}" == *[[:space:]]* ]]; then
        log_error "the stack has no controller container to take zrok2 from"
        return 1
    fi
    _record="$(docker inspect --type container --format "${CONTAINER_FORMAT}" "${_id}" 2>/dev/null)" || _record=""
    IFS='|' read -r _cid _name _project _service _oneoff _ref _image _state _exit <<< "${_record}"
    if [[ "${_image}" != "${CANDIDATE_IMAGE_ID}" || "${_state}" != running ]]; then
        log_error "the controller's container is '${_state}' on the image '${_image}', not running the candidate '${CANDIDATE_IMAGE_ID}'"
        return 1
    fi
    SC_WORK="$(mktemp -d)"
    SC_ZROK2="${SC_WORK}/zrok2"
    redacted compose_in_project cp zrok2-controller:/usr/local/bin/zrok2 "${SC_ZROK2}" || return 1
    chmod 0755 "${SC_ZROK2}"
    _identity="$("${SC_ZROK2}" version 2>/dev/null | sed 's/\x1b\[[0-9;]*m//g' \
        | awk 'NF { line = $0 } END { gsub(/^[[:space:]]+|[[:space:]]+$/, "", line); print line }')"
    check_identity "the scenarios' zrok2, copied from the controller's container" "${_identity}" || return 1
    SC_RUN="$(head -c 32 /dev/urandom | sha256sum | cut -c1-8)"
    SC_ZONE="${ZROK2_DNS_ZONE:-}"
    SC_FRONTEND_PORT="${ZROK2_FRONTEND_PORT:-8080}"
    if ! sc_value "${SC_ZONE}"; then
        log_error "the instance's DNS zone '${SC_ZONE}' is not a plain host name"
        return 1
    fi
    export ZROK2_API_ENDPOINT="http://127.0.0.1:${ZROK2_CTRL_PORT:-18080}"
}

run_scenarios() {
    sc_prepare
    sc_account owner
    sc_account accessor
    sc_private_access
    sc_routing
    sc_metrics
    if (( RECOVERY )); then
        sc_recovery
    else
        log_info "the recovery scenario is not run: it takes --recovery"
        summary_line "- recovery: not run (it takes --recovery)"
    fi
}

# sc_cleanup: releases what the scenarios created, whether they passed or not: restores the frontend's broker
# permissions if they are cleared, stops every child (an access before the shares), deletes the reserved names and
# disables both environments, which releases anything a child left. fails when any of it fails.
sc_cleanup() {
    local _status=0 _name _entry _label
    local -a _children
    log_section "Scenario clean up"
    if (( SC_BROKER_BLOCKED )); then
        if sc_broker set_permissions -p / "${SC_BROKER_USER}" '.*' '.*' '.*'; then
            SC_BROKER_BLOCKED=0
            log_info "restored the permissions of '${SC_BROKER_USER}'"
        else
            _status=1
        fi
    fi
    _children=("${!SC_PID[@]}")
    for _name in private-access "${_children[@]}"; do
        sc_stop "${_name}" || _status=1
    done
    for _entry in "${SC_NAMES[@]}"; do
        sc_zrok2 "delete-name-${_entry#* }" "${_entry%% *}" delete name "${_entry#* }" || _status=1
    done
    for _label in "${SC_ENABLED[@]}"; do
        sc_zrok2 "disable-${_label}" "${_label}" disable || _status=1
    done
    if [[ -n "${SC_WORK}" ]] && ! rm -rf -- "${SC_WORK}"; then
        log_error "could not remove the scenarios' work directory '${SC_WORK}'"
        _status=1
    fi
    (( _status )) || log_pass "every share, access, reserved name and environment the scenarios created was released"
    return "${_status}"
}

_sc_err() {
    local _status=$? _command="${BASH_COMMAND}"
    [[ "${_command}" != return* ]] || _command="a function called on this line failed"
    log_error "FAILED at line ${BASH_LINENO[0]}: ${_command} (exit ${_status})"
}

_sc_exit() {
    local _status=$?
    set +o errexit
    trap - EXIT ERR INT TERM
    if ! sc_cleanup; then
        log_error "the scenarios' clean up failed"
        (( _status )) || _status=1
    fi
    echo >&2
    if (( _status == 0 )); then
        log_pass "dangerous.docker.test: scenarios PASSED${PROVENANCE_NOTE:+ (${PROVENANCE_NOTE})}"
    else
        log_error "dangerous.docker.test: scenarios FAILED (exit ${_status})"
        summary_line ""
        summary_line "**The end-to-end scenarios failed.**"
    fi
    exit "${_status}"
}

# ============================================================
# Cleanup
# ============================================================

KEEP=0
COMPOSE_PROJECT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ENV_FILE="${COMPOSE_PROJECT_DIR}/.env"

# teardown: removes the stack and verifies that it is gone. it fails when compose fails to remove it or anything of
# the project remains, and reports either.
teardown() {
    local _status=0
    log_section "Tear down"
    redacted compose_down || _status=$?
    (( ! _status )) || log_error "the tear down failed (exit ${_status})"
    verify_teardown || _status=1
    return "${_status}"
}

cleanup_on_exit() {
    local _real_exit=$?
    set +o errexit
    # Catch nounset/syntax errors that bypass the ERR trap.
    if (( _real_exit != 0 && _exit_code == 0 )); then
        _exit_code="${_real_exit}"
        _fail_summary="exited with status ${_real_exit} (may be nounset or syntax error)"
    fi
    if (( ! _setup_started )); then
        log_info "the run stopped before its setup; any existing stack was left as it was"
    elif (( KEEP )); then
        log_info "keeping stack (--keep); run with --only-clean to tear down"
    elif ! teardown && (( _exit_code == 0 )); then
        # an earlier failure stays the one reported; the tear down's own is shown above
        _exit_code=1
        _fail_summary="the tear down failed or left the stack behind"
    fi
    if ! remove_build_context; then
        log_error "could not remove the candidate's build context '${_build_context}'"
        if (( _exit_code == 0 )); then
            _exit_code=1
            _fail_summary="could not remove the candidate's build context"
        fi
    fi

    echo >&2
    if (( _exit_code == 0 )); then
        log_pass "dangerous.docker.test: PASSED${PROVENANCE_NOTE:+ (${PROVENANCE_NOTE})}"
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
# set once the run enters its pre-test cleanup, after the candidate is identified and the warning has passed. before
# that, an exit, failed or interrupted, leaves any existing stack as it was, --keep or not.
_setup_started=0
# set when the run verifies less than the candidate against an expected revision; the result line names it
PROVENANCE_NOTE=""
_err_handler() {
    _exit_code=$?
    trap - ERR
    # the trap runs in the frame of the failed command. when that command was a function, such as redacted or
    # retry, BASH_COMMAND still holds the function's own 'return'.
    local _command="${BASH_COMMAND}"
    [[ "${_command}" != return* ]] || _command="a function called on this line failed"
    _fail_summary="FAILED at line ${BASH_LINENO[0]}: ${_command} (exit ${_exit_code})"
    log_error "${_fail_summary}"
    # before the setup, the stack is not this run's, so there is nothing of it to diagnose
    (( ! _setup_started )) || dump_logs >&2
}
trap '_err_handler' ERR

# ============================================================
# Parse CLI arguments
# ============================================================

usage() {
    trap - EXIT ERR  # don't tear down on usage/help exits
    cat >&2 <<'EOF'
Usage: dangerous.docker.test.bash [OPTIONS]

  --source-dir <dir>         zrok source tree root (default: auto-detected)
  --expected-revision <sha>  fail unless the source tree's commit is this one
  --ziti-repo <repo>         Ziti image repo prefix (default: docker.io/openziti)
  --ziti-tag <tag>           Ziti controller+router image tag (default: latest)
  --keep                     keep the stack running on exit (for inspection)
  --only-clean               tear down a kept instance (volumes included), verify
                             that it is gone, and exit
  --diagnostics              print the stack's status, redacted, and exit
  --inventory                count what remains on a kept instance's controller, and
                             fail on a temporary resource the tests did not release
  --scenarios                run the end-to-end scenarios on a kept instance (private
                             access, public and named routing, metrics attribution),
                             release what they created, and exit
  --recovery                 with --scenarios, also run the dynamic frontend's recovery
                             scenario, which reconfigures the frontend and interrupts its
                             AMQP subscription

State from a prior run is always destroyed at the start via 'docker compose
down -v'. Use --keep to leave the stack running for post-mortem inspection.
Use --only-clean to tear down without re-running the test.
EOF
    exit 1
}

SOURCE_DIR=""
EXPECTED_REVISION=""
ZITI_REPO=""
ZITI_TAG=""
ONLY_CLEAN=0
DIAGNOSTICS=0
INVENTORY=0
SCENARIOS=0
RECOVERY=0
while [[ $# -gt 0 ]]; do
    case "$1" in
        --source-dir)        SOURCE_DIR="$2"; shift 2 ;;
        --expected-revision) EXPECTED_REVISION="$2"; shift 2 ;;
        --ziti-repo)         ZITI_REPO="$2"; shift 2 ;;
        --ziti-tag)          ZITI_TAG="$2"; shift 2 ;;
        --keep)              KEEP=1; shift ;;
        --only-clean)        ONLY_CLEAN=1; shift ;;
        --diagnostics)       DIAGNOSTICS=1; shift ;;
        --inventory)         INVENTORY=1; shift ;;
        --scenarios)         SCENARIOS=1; shift ;;
        --recovery)          RECOVERY=1; shift ;;
        *)                   usage ;;
    esac
done

(( ! RECOVERY || SCENARIOS )) || usage
if [[ -z "${SOURCE_DIR}" ]]; then
    SOURCE_DIR="$(cd "${COMPOSE_PROJECT_DIR}/../../.." && pwd)"
fi
[[ -d "${SOURCE_DIR}" ]] || { trap - EXIT ERR; log_error "source dir '${SOURCE_DIR}' not found"; exit 1; }

# the stack's own files; compose_candidate adds compose.candidate.yml where containers are created. compose.build.yml
# is not used: the candidate image is built once, by build_candidate. the project's name is pinned to the one the
# canary's ownership is checked against.
export COMPOSE_FILE="compose.yml:compose.canary.yml"
export COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT}"

if (( ONLY_CLEAN )); then
    trap - EXIT ERR  # teardown is intentional here; don't double-run it on exit
    log_section "Clean only"
    if ! teardown; then
        log_error "dangerous.docker.test: clean FAILED"
        exit 1
    fi
    log_info "clean complete"
    exit 0
fi

if (( DIAGNOSTICS )); then
    trap - EXIT ERR  # read-only; never tears down, never fails the caller
    log_section "Diagnostics"
    dump_logs
    exit 0
fi

# read-only, and run after the tests: what they left on the kept instance's controller. its result is the step's.
if (( INVENTORY )); then
    trap - EXIT ERR
    log_section "Controller inventory"
    register_env_secrets
    if ! verify_inventory inventory_query; then
        log_error "dangerous.docker.test: inventory FAILED"
        exit 1
    fi
    exit 0
fi

# run on a kept stack once the Python tests have finished, before the inventory. the candidate is identified as for a
# deployment, and the scenarios run the zrok2 binary of the controller container that runs its image. whatever the
# outcome, they release what they created on the way out (_sc_exit), and the run's result is theirs and their clean
# up's.
if (( SCENARIOS )); then
    trap - EXIT ERR
    log_section "End-to-end scenarios"
    register_env_secrets
    if ! resolve_candidate "${SOURCE_DIR}" "${EXPECTED_REVISION}" no; then
        log_error "dangerous.docker.test: scenarios FAILED (the candidate could not be identified)"
        exit 1
    fi
    trap '_sc_exit' EXIT
    trap '_sc_err' ERR
    trap 'exit 130' INT
    trap 'exit 143' TERM
    run_scenarios
    exit 0
fi

# the candidate is identified before anything is changed. a checkout that cannot identify it leaves any kept stack
# alone. untracked files are not refused: build_candidate reads the commit's files alone.
if ! resolve_candidate "${SOURCE_DIR}" "${EXPECTED_REVISION}" no; then
    trap - EXIT ERR
    log_error "dangerous.docker.test: FAILED (the candidate could not be identified; nothing was changed)"
    exit 1
fi
summary_line ""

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

_setup_started=1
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

log_section "Phase 2: Build the candidate and start Docker Compose stack"

build_candidate

log_info "starting the stack on the candidate image (waiting up to 300s for health)..."

# no --build, and compose.candidate.yml forbids pulling: a zrok2 service without the candidate image fails here
compose_up() { compose_candidate --profile metrics up -d --wait --wait-timeout 300; }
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
    grep -oP '"controllerVersion"\s*:\s*"\K[^"]+' || true)
check_identity "the running controller" "${_version}"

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
# prints is redacted and prefixed. It runs as a named container, not --rm, so
# that the image it ran can be read once it has exited; the tear down removes
# it.
run_canary() { ZROK2_CANARY_HANDOVER=1 compose_candidate run --name "${CANARY_CONTAINER}" canary; }
redacted --registering run_canary
log_pass "canary public-proxy looper passed"

# ============================================================
# Phase 4a: Verify the candidate's provenance
# ============================================================

log_section "Phase 4a: Verify the candidate's provenance"

verify_provenance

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

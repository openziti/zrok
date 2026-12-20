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
#
# Examples:
#   bash dangerous.docker.test.bash
#   bash dangerous.docker.test.bash --ziti-repo docker.io/openziti --ziti-tag 1.6.14 --keep
#   bash dangerous.docker.test.bash --ziti-repo docker.io/kbingham --ziti-tag latest --keep
#   bash dangerous.docker.test.bash --only-clean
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
            account/canary|account/python-integration|account/python-example|account/go-integration|account/linux-test)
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
    local _inspected _revision_label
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
    if ! _inspected="$(docker image inspect --format \
            '{{.Id}}|{{index .Config.Labels "org.opencontainers.image.revision"}}' "${CANDIDATE_IMAGE}" 2>/dev/null)"; then
        log_error "the candidate image '${CANDIDATE_IMAGE}' does not exist after its build"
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
        *)                   usage ;;
    esac
done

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

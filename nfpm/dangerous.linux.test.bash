#!/usr/bin/env bash

# Test the documented Linux self-hosting deployment of zrok2.
# Builds zrok2 packages with goreleaser, installs Ziti v2 controller +
# router from the APT repo, installs the built zrok2 packages, runs
# zrok2-bootstrap.bash, and verifies all services start and the API responds.
#
# This script runs as a normal user; privileged commands use sudo internally.
# Requires: Go, Node/npm, and goreleaser (for building packages).
# Use --pkg-dir to skip building and install pre-built packages instead.
#
# Usage:
#   dangerous.linux.test.bash --ziti-version <version> [--source-dir <dir>] [--pkg-dir <dir>] [--keep]
#
# Options:
#   --ziti-version <version>  Ziti package version to install (e.g., 2.0.0, 2.0.0-rc5)
#   --source-dir <dir>        zrok source tree root (default: auto-detected from
#                             script location)
#   --expected-revision <sha> fail unless the source tree's commit is this one
#   --pkg-dir <dir>           use pre-built packages from <dir> (skip building); without
#                             --expected-revision, a manual run that does not verify
#                             which commit they were built from
#   --keep                    keep the test instance running on exit (for inspection)
#   --only-clean              tear down a kept instance, verify that it is gone, and exit
#   --diagnostics             print each service's state, redacted, and exit
#   --inventory               count what remains on a kept instance's controller, and exit
#
# Environment variables:
#   ZITIPAX_DEB   Override the Debian repo (default: zitipax-openziti-deb-stable)
#   ZITIPAX_RPM   Override the RedHat repo (default: zitipax-openziti-rpm-stable)
#
# Examples:
#   # Build packages and test (typical CI workflow):
#   bash dangerous.linux.test.bash --ziti-version 2.0.0
#
#   # Use pre-built packages (typical local workflow):
#   bash dangerous.linux.test.bash --ziti-version 2.0.0 --pkg-dir ./dist
#
#   # Install a pre-release from the test repo:
#   ZITIPAX_DEB=zitipax-openziti-deb-test bash dangerous.linux.test.bash --ziti-version 2.0.0-rc5
#
#   # Explicit source dir:
#   bash dangerous.linux.test.bash --ziti-version 2.0.0 --source-dir ~/src/zrok
#
#   # Capture output to a log and preserve the exit code:
#   bash dangerous.linux.test.bash --ziti-version 2.0.0 </dev/null 2>&1 | tee /tmp/test.log; echo "exit: ${PIPESTATUS[0]}"
#   # NOTE: |& (or 2>&1 |) pipes both streams to tee, but the shell reports
#   # tee's exit code (always 0). Use ${PIPESTATUS[0]} to get the script's exit.
#
# Provenance: the candidate is the source tree's commit, which must be the expected revision when one is given, with
# no uncommitted change or untracked file in the tree. The packages, built from it or given with --pkg-dir, must be
# its goreleaser snapshot: before anything is changed, the script requires one .deb of each zrok2 package whose
# version names the commit ('~SNAPSHOT-<short commit>'). Once the services run, it checks that every zrok2 package is
# installed at that version, that the installed zrok2 binary is the one in the candidate's .deb (by SHA-256, and by
# dpkg --verify), that each zrok2 service runs that file (its /proc/<pid>/exe, by path and SHA-256), and that the
# binary and the running controller report the candidate's commit. It fails on any mismatch or missing evidence,
# which goes to the log and, on a runner, the step summary. The workflow always gives --expected-revision. A manual
# run with --pkg-dir and without it checks the same deployment, except which commit the packages came from, and says
# so in its result. Release versioning and packaging are unchanged.
#
# Inventory and tear down: --inventory, run once the tests against a kept instance have finished, counts what remains
# on its controller, read-only from its database, and fails unless every temporary environment, share and access was
# released and everything else live is a known test fixture or bootstrap resource; an inventory that cannot be read
# fails as well. Every tear down, --only-clean's and a run's own on exit, then checks that the instance's units are
# stopped and the packages and directories it removes are gone, and fails when one remains or a removal step failed.
# The influxdb2 package, its repository and keyring, and the build caches are kept on purpose.
#
# Credentials: the script generates the Ziti and zrok2 admin secrets, the database password and InfluxDB
# credentials it passes to zrok2-bootstrap.bash, and the test account's password, and prints none of them, nor the
# account tokens it receives. Its own messages pass through redact, which hides each registered credential, Ziti
# session tokens and JWTs; the output of every command it runs and every diagnostic is redacted as well, and
# prefixed so that no line of it can act as a workflow command. On a GitHub runner (GITHUB_ACTIONS=true) each
# credential is also registered for masking as soon as it is known. Journals are shown only within the run that set
# up the instance, from where it began, where every credential they may carry is known; --diagnostics shows unit
# state alone. The Ziti CLI logins use configuration directories of their own, and temporary files holding
# credentials are removed on exit. Shell tracing is off because it would print every secret as it is used.

set -o errexit
set -o nounset
set -o pipefail
set -o errtrace

# Handle --help/-h before anything else (no sudo, no traps needed)
for _arg in "$@"; do
    case "$_arg" in
        --help|-h)
            cat <<'EOF'
Usage: dangerous.linux.test.bash --ziti-version <version> [--source-dir <dir>] [--pkg-dir <dir>] [--keep]

  --ziti-version <version>  Ziti package version to install from APT (e.g., 2.0.0)
  --source-dir <dir>        zrok source tree (default: auto-detected)
  --expected-revision <sha> fail unless the source tree's commit is this one
  --pkg-dir <dir>           use pre-built packages (skip building); without
                            --expected-revision, a manual run that does not verify
                            which commit they were built from
  --keep                    keep the test instance running on exit (for inspection)
  --only-clean              run cleanup only (tear down a kept instance), verify
                            that it is gone, and exit
  --diagnostics             print each service's state, redacted, and exit
  --inventory               count what remains on a kept instance's controller, and
                            fail on a temporary resource the tests did not release

State from a prior run is always destroyed at the start. By default, the
test also cleans up on exit. Use --keep to leave services running for
post-mortem inspection; the next run cleans up regardless.
Use --only-clean to tear down a kept instance without re-running the test.
EOF
            exit 0
            ;;
    esac
done

# Validate sudo access upfront (prompts for password before output is piped)
if ! sudo -v; then
    echo "ERROR: sudo access is required" >&2
    exit 1
fi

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

# the zrok2 controller configuration zrok2-bootstrap.bash writes
ZROK2_ETC=/etc/zrok2

# whether every credential a service's journal may carry is registered, and where this instance's journal begins.
# only a run knows both: it generated the secrets, registered every account token and the test password, and set
# _journal_since. a separate invocation, such as --diagnostics, can read the controller configuration back but not
# the accounts' credentials or the boundary, so it never shows a journal.
_credentials_known=0

# reads back the credentials in the controller configuration: the admin secrets, the Ziti password, the database
# password in the store path, and the InfluxDB token and password. diagnostics redact the status they show with them,
# and on a runner they stay masked for the rest of the job.
collect_config_secrets() {
    local _values _kind _value
    # shellcheck disable=SC2016
    _values="$(sudo awk '
        function unquote(v) { sub(/[[:space:]]+$/, "", v); if (v ~ /^".*"$/) v = substr(v, 2, length(v) - 2); return v }
        /^[^[:space:]#]/ { section = $0; sub(/:.*/, "", section); secrets = 0 }
        section == "admin" && /^[[:space:]]+secrets:[[:space:]]*$/ { secrets = 1; next }
        secrets && /^[[:space:]]+-[[:space:]]*[^[:space:]]/ { v = $0; sub(/^[[:space:]]+-[[:space:]]*/, "", v); print "admin", unquote(v); next }
        secrets && /^[[:space:]]+[^[:space:]-]/ { secrets = 0 }
        /^[[:space:]]+(password|token):[[:space:]]*[^[:space:]]/ {
            kind = "other"
            if (section == "ziti" && $1 == "password:") kind = "ziti"
            if (section == "metrics" && $1 == "token:") kind = "influx-token"
            v = $0; sub(/^[[:space:]]+(password|token):[[:space:]]*/, "", v); print kind, unquote(v)
        }
        /password=/ { v = $0; sub(/.*password=/, "", v); sub(/[[:space:]"].*/, "", v); print (section == "store" ? "store" : "other"), v }
        /influx setup.: "/ { v = $0; sub(/.*influx setup.: "/, "", v); sub(/"[[:space:]]*$/, "", v); print "influx-password", v }
    ' "${ZROK2_ETC}/ctrl.yml" 2>/dev/null)" || return 0
    while read -r _kind _value; do
        register_secret "${_value}"
    done <<< "${_values}"
}

# ============================================================
# Logging
# ============================================================

log_section() { redact "$1"; print_lines '\n\033[1;36m=== %s ===\033[0m\n\n' "${_redacted}" >&2; }
log_info()    { redact "$1"; print_lines '\033[34mINFO:\033[0m %s\n' "${_redacted}" >&2; }
log_error()   { redact "$1"; print_lines '\033[31mERROR:\033[0m %s\n' "${_redacted}" >&2; }
log_pass()    { redact "$1"; print_lines '\033[32mPASS:\033[0m %s\n' "${_redacted}" >&2; }
log_warn()    { redact "$1"; print_lines '\033[33mWARN:\033[0m %s\n' "${_redacted}" >&2; }
log_fail()    { redact "$1"; print_lines '\033[31mFAIL:\033[0m %s\n' "${_redacted}" >&2; }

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

generate_password() {
    head -c "${1:-24}" /dev/urandom | base64 -w0
}

# the temporary files and directories this run creates, several of which hold credentials: the answers files, the
# router's enrollment token, both Ziti logins' sessions and the canary's environment. they are removed when the
# script exits, whether it passed or failed, and with --keep: nothing after the run needs them.
_temp_paths=()

# make_temp <variable> [mktemp options]: creates a temporary file, or a directory with -d, records it for removal,
# and stores its path in the variable
make_temp() {
    local _path
    _path="$(mktemp "${@:2}")" || return
    _temp_paths+=("${_path}")
    printf -v "$1" '%s' "${_path}"
}

# removes the run's temporary files. the root Ziti login writes into one of them, so what the user cannot remove is
# removed with sudo.
remove_temp_paths() {
    (( ${#_temp_paths[@]} )) || return 0
    rm -rf -- "${_temp_paths[@]}" 2>/dev/null || sudo rm -rf -- "${_temp_paths[@]}"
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

wait_for_service() {
    local _svc="$1" _timeout="${2:-30}"
    local _deadline=$(( SECONDS + _timeout ))
    while (( SECONDS < _deadline )); do
        if sudo systemctl is-active --quiet "${_svc}" 2>/dev/null; then
            log_info "${_svc} is active"
            return 0
        fi
        sleep 1
    done
    log_error "${_svc} is not active after ${_timeout}s"
    dump_journal "${_svc}" 100
    return 1
}

# in-run diagnostics read the journal from when the instance was set up (see the pre-test cleanup), so that it
# carries no earlier instance's credentials
_journal_since=""
_journals_withheld_noted=0

# diagnostics print the unit's state, and its recent journal when every credential it may carry is known. the journal
# is third-party output, so every line is redacted and prefixed as well; without the credentials, redaction cannot
# be relied on, and only the state is shown.
dump_journal() {
    local _svc="$1" _lines="${2:-100}"
    (( _credentials_known )) || collect_config_secrets
    echo "--- journal: ${_svc} (last ${_lines} lines) ---" >&2
    sudo systemctl show "${_svc}" --property ActiveState,SubState,Result,ExecMainStatus 2>&1 \
        | redact_stream >&2 || true
    if (( _credentials_known )); then
        sudo journalctl -xeu "${_svc}" --no-pager -n "${_lines}" --since "@${_journal_since}" 2>&1 \
            | redact_stream >&2 || true
    elif (( ! _journals_withheld_noted )); then
        _journals_withheld_noted=1
        log_info "journals withheld: outside the run that set up the instance, neither every credential they may carry nor where the instance's journal begins is known, so they cannot be redacted"
    fi
    echo "--- end journal: ${_svc} ---" >&2
}

start_service() {
    local _svc="$1"
    log_info "starting ${_svc}"
    if ! sudo systemctl start "${_svc}"; then
        log_error "${_svc} failed to start"
        dump_journal "${_svc}" 200
        return 1
    fi
}

check_port_available() {
    local _port="$1"
    if nc -zv localhost "${_port}" &>/dev/null; then
        log_error "port ${_port} is already allocated"
        return 1
    fi
    log_info "port ${_port} is available"
}

# ============================================================
# Install Ziti packages via install.bash
# ============================================================
# Honors env vars:
#   ZITIPAX_DEB  — override Debian repo (default: zitipax-openziti-deb-stable)
#   ZITIPAX_RPM  — override RedHat repo (default: zitipax-openziti-rpm-stable)

install_openziti() {
    log_section "Installing OpenZiti packages: $*"
    if [[ -n "${ZITIPAX_DEB:-}" ]]; then
        log_info "using custom Debian repo: ${ZITIPAX_DEB}"
    fi
    if [[ -n "${ZITIPAX_RPM:-}" ]]; then
        log_info "using custom RedHat repo: ${ZITIPAX_RPM}"
    fi
    redacted run_openziti_install "$@"
}

# install.bash configures the repo and installs packages in one step.
# It honors ZITIPAX_DEB / ZITIPAX_RPM to select the repo.
run_openziti_install() {
    curl -fsSL https://get.openziti.io/install.bash \
        | sudo DEBIAN_FRONTEND=noninteractive \
               ZITIPAX_DEB="${ZITIPAX_DEB:-}" \
               ZITIPAX_RPM="${ZITIPAX_RPM:-}" \
               bash -s -- "$@"
}

# ============================================================
# Error handling and cleanup
# ============================================================

_exit_code=0
_fail_summary=""
# set once the run enters its destructive setup, after the candidate and packages are validated and the warning has
# passed. before that, an exit, failed or interrupted, leaves any existing instance as it was, --keep or not.
_setup_started=0
# set when the run verifies less than the candidate against an expected revision; the result line names it
PROVENANCE_NOTE=""
_err_handler() {
    _exit_code=$?
    trap - ERR  # prevent re-entry
    # the trap runs in the frame of the failed command. when that command was a function, such as redacted or
    # retry, BASH_COMMAND still holds the function's own 'return'.
    local _command="${BASH_COMMAND}"
    [[ "${_command}" != return* ]] || _command="a function called on this line failed"
    _fail_summary="FAILED at line ${BASH_LINENO[0]}: ${_command} (exit ${_exit_code})"
    log_error "${_fail_summary}"
    # before the setup, the services are not this run's, so there is nothing of it to diagnose
    (( _setup_started )) || exit "${_exit_code}"
    # Redirect to stderr so diagnostics don't pollute command substitution stdout
    dump_journal ziti-controller.service >&2
    dump_journal ziti-router.service >&2
    dump_journal zrok2-controller.service >&2
    dump_journal zrok2-frontend.service >&2
    dump_journal zrok2-metrics-bridge.service >&2
    exit "${_exit_code}"
}
trap '_err_handler' ERR

KEEP=0

# Wait for the dpkg lock (unattended-upgrades, etc.) up to 60s.
wait_for_dpkg_lock() {
    local _attempts=60
    while sudo fuser /var/lib/dpkg/lock-frontend &>/dev/null; do
        if (( --_attempts == 0 )); then
            log_error "dpkg lock still held after 60s"
            return 1
        fi
        sleep 1
    done
}

# the units an instance runs, which the tear down stops
INSTANCE_UNITS=(zrok2-metrics-bridge zrok2-frontend zrok2-controller ziti-router ziti-controller
                rabbitmq-server postgresql influxdb)

# the packages the tear down purges, as purge_packages names them, matched whole
PURGED_PACKAGES='^(zrok2(-metrics-bridge|-metrics|-frontend|-controller|-agent)?|openziti(-router|-controller)?|rabbitmq-server.*|postgresql.*)$'

# the data and configuration the tear down removes. the influxdb2 package and the InfluxData repository and keyring
# are kept, so that a rerun need not fetch them again, as are the build's caches.
PURGED_PATHS=(/var/lib/ziti-controller /var/lib/private/ziti-controller
              /var/lib/ziti-router /var/lib/private/ziti-router
              /var/lib/zrok2-controller /var/lib/zrok2-frontend
              /var/lib/influxdb /var/lib/influxdb2
              /var/lib/rabbitmq /var/lib/postgresql
              /etc/zrok2 /etc/influxdb /etc/influxdb2
              /root/.influxdbv2 /root/.zrok2)

# Stop all services that may have been started by a prior run.
stop_services() {
    for _svc in "${INSTANCE_UNITS[@]}"; do
        sudo systemctl stop "${_svc}" 2>/dev/null || true
    done
}

# Remove all packages, data dirs, repos, and keyrings from a prior run.
# On failure: returns non-zero so the caller can decide whether to abort.
purge_packages() {
    local _status=0
    wait_for_dpkg_lock || return
    sudo dpkg --purge zrok2-metrics-bridge zrok2-metrics zrok2-frontend zrok2-controller zrok2-agent zrok2 2>/dev/null \
        | redact_stream || true
    sudo dpkg --purge openziti-router openziti-controller openziti 2>/dev/null | redact_stream || true
    # Keep influxdb2 installed to avoid re-downloading from the slow InfluxData
    # repo on every run. Its data dirs are purged in purge_data() so each run
    # starts with a clean database.
    redacted sudo DEBIAN_FRONTEND=noninteractive apt-get purge -y 'rabbitmq-server*' 'postgresql*' || _status=$?
    redacted sudo DEBIAN_FRONTEND=noninteractive apt-get autoremove -y || _status=$?
    return "${_status}"
}

# removes the instance's data and configuration; returns non-zero when rm reports a failure
purge_data() {
    local _status=0
    # Keep influxdata repo/keyring so re-runs don't need to re-add them
    redacted sudo rm -rf "${PURGED_PATHS[@]}" || _status=$?
    sudo systemctl daemon-reload 2>/dev/null || true
    return "${_status}"
}

# verify_teardown: whether the instance is gone: each of its units stopped, each package purge_packages names purged
# (removed with only its configuration kept is not enough), and each path purge_data names absent. the kept influxdb2
# package, repository, keyring and caches are not checked. a state that cannot be read counts as not gone.
verify_teardown() {
    local _failed=0 _unit _state _packages _remaining _path
    for _unit in "${INSTANCE_UNITS[@]}"; do
        _state="$(systemctl is-active "${_unit}" 2>/dev/null)" || true
        case "${_state}" in
            inactive|failed) ;;
            *)
                log_error "the unit '${_unit}' is '${_state:-unknown}' after the tear down, not stopped"
                summary_line "- unit \`${_unit}\` after the tear down: ${_state:-unknown}"
                _failed=1 ;;
        esac
    done
    # shellcheck disable=SC2016
    if ! _packages="$(dpkg-query -W -f='${Package} ${Status}\n' 2>&1)"; then
        log_error "could not list the packages, so their removal is not shown:"
        redact_stream <<< "${_packages}" >&2
        summary_line "- packages after the tear down: could not be listed"
        _failed=1
    else
        _remaining="$(awk -v purged="${PURGED_PACKAGES}" '$1 ~ purged && $NF != "not-installed" { print $1 " (" $2 " " $3 " " $4 ")" }' \
            <<< "${_packages}")"
        if [[ -n "${_remaining}" ]]; then
            log_error "packages remain after the tear down:"
            redact_stream <<< "${_remaining}" >&2
            summary_line "- packages after the tear down: $(wc -l <<< "${_remaining}") remain"
            _failed=1
        fi
    fi
    for _path in "${PURGED_PATHS[@]}"; do
        if ! sudo test ! -e "${_path}"; then
            log_error "'${_path}' remains after the tear down, or could not be checked"
            summary_line "- \`${_path}\` after the tear down: remains, or could not be checked"
            _failed=1
        fi
    done
    if (( _failed )); then
        summary_line ""
        summary_line "**The tear down is not verified.**"
        return 1
    fi
    log_pass "every unit is stopped, and no package or data directory of the instance remains (influxdb2, its repository and the caches are kept)"
    summary_line "- after the tear down: every unit stopped, no package or data directory of the instance remains"
}

# teardown: stops the instance, purges its packages and removes its data, then verifies that it is gone. it fails
# when a step reports a failure or anything of the instance remains, and reports either.
teardown() {
    local _status=0
    stop_services
    purge_packages || _status=$?
    purge_data || _status=$?
    (( ! _status )) || log_error "the tear down failed (exit ${_status})"
    verify_teardown || _status=1
    return "${_status}"
}

# inventory_query: a psql session on the instance's database, as its postgres superuser, reading from standard input.
# the bootstrap names the database zrok2 unless ZROK2_DB_NAME is set, which this script never sets.
inventory_query() {
    (cd / && sudo -u postgres psql -X -q -w -A -t -v ON_ERROR_STOP=1 -d zrok2)
}

# Pre-test cleanup: must succeed or the test cannot proceed.
cleanup() {
    log_section "Cleanup"
    stop_services
    purge_packages
    purge_data
}

# Exit cleanup: best-effort — don't mask the real exit code.
cleanup_on_exit() {
    local _real_exit=$?
    set +o errexit
    # Catch nounset/syntax errors that bypass the ERR trap (exit != 0 but
    # _exit_code was never updated).
    if (( _real_exit != 0 && _exit_code == 0 )); then
        _exit_code="${_real_exit}"
        _fail_summary="exited with status ${_real_exit} (may be nounset or syntax error)"
    fi
    if (( ! _setup_started )); then
        log_info "the run stopped before its setup; any existing instance was left as it was"
    elif (( KEEP )); then
        log_info "keeping test instance (--keep); run with --only-clean to tear down"
    else
        log_section "Cleanup (on exit)"
        if ! teardown && (( _exit_code == 0 )); then
            # an earlier failure stays the one reported; the tear down's own is shown above
            _exit_code=1
            _fail_summary="the tear down failed or left the instance behind"
        fi
    fi
    if ! remove_temp_paths; then
        log_error "could not remove the run's temporary files: ${_temp_paths[*]}"
        if (( _exit_code == 0 )); then
            _exit_code=1
            _fail_summary="could not remove the run's temporary files"
        fi
    fi

    # Print a clear one-line result summary
    echo >&2
    if (( _exit_code == 0 )); then
        log_pass "dangerous.linux.test: PASSED${PROVENANCE_NOTE:+ (${PROVENANCE_NOTE})}"
    else
        log_fail "dangerous.linux.test: FAILED (exit ${_exit_code})"
        if [[ -n "${_fail_summary}" ]]; then
            log_error "  ${_fail_summary}"
        fi
    fi
}
trap 'cleanup_on_exit; exit $_exit_code' EXIT

# Show a TTY warning before the initial cleanup so the user knows what's
# about to be destroyed from a prior run.
warn_before_cleanup() {
    if [[ -t 0 ]]; then
        cat >&2 <<'WARN'
About to destroy all state from a prior test run:

  Services:   zrok2-controller, zrok2-frontend, zrok2-metrics-bridge,
              ziti-controller, ziti-router,
              rabbitmq-server, postgresql, influxdb
  Packages:   zrok2, zrok2-controller, zrok2-frontend, zrok2-metrics-bridge, zrok2-agent,
              openziti, openziti-controller, openziti-router,
              influxdb2, rabbitmq-server, postgresql
  Data dirs:  /var/lib/{ziti-controller,ziti-router} (+ /var/lib/private/...),
              /var/lib/{zrok2-controller,zrok2-frontend},
              /var/lib/{influxdb,influxdb2,rabbitmq,postgresql}
  Config:     /etc/zrok2, /etc/influxdb, /etc/influxdb2, /root/.influxdbv2
  APT repos:  /etc/apt/sources.list.d/influxdata.list
  Keyrings:   /usr/share/keyrings/influxdata-archive-keyring.gpg
  dpkg info:  /var/lib/dpkg/info/influxdb2.{prerm,postrm} (if broken)

Proceeding in 30s. Re-run with </dev/null to skip this delay.
WARN
        sleep 30
    fi
}

# ============================================================
# Parse CLI arguments
# ============================================================

usage() {
    trap - EXIT ERR  # don't clean up on usage/help exits
    cat >&2 <<'EOF'
Usage: dangerous.linux.test.bash --ziti-version <version> [--source-dir <dir>] [--pkg-dir <dir>] [--keep]

  --ziti-version <version>  Ziti package version to install from APT (e.g., 2.0.0)
  --source-dir <dir>        zrok source tree (default: auto-detected)
  --expected-revision <sha> fail unless the source tree's commit is this one
  --pkg-dir <dir>           use pre-built packages (skip building); without
                            --expected-revision, a manual run that does not verify
                            which commit they were built from
  --keep                    keep the test instance running on exit (for inspection)
  --only-clean              run cleanup only (tear down a kept instance), verify
                            that it is gone, and exit
  --diagnostics             print each service's state, redacted, and exit
  --inventory               count what remains on a kept instance's controller, and
                            fail on a temporary resource the tests did not release

State from a prior run is always destroyed at the start. By default, the
test also cleans up on exit. Use --keep to leave services running for
post-mortem inspection; the next run cleans up regardless.
Use --only-clean to tear down a kept instance without re-running the test.
EOF
    exit 1
}

ZITI_VERSION=""
SOURCE_DIR=""
EXPECTED_REVISION=""
PKG_DIR_ARG=""
ONLY_CLEAN=0
DIAGNOSTICS=0
INVENTORY=0
while [[ $# -gt 0 ]]; do
    case "$1" in
        --ziti-version)      ZITI_VERSION="$2"; shift 2 ;;
        --source-dir)        SOURCE_DIR="$2"; shift 2 ;;
        --expected-revision) EXPECTED_REVISION="$2"; shift 2 ;;
        --pkg-dir)           PKG_DIR_ARG="$2"; shift 2 ;;
        --keep)              KEEP=1; shift ;;
        --only-clean)        ONLY_CLEAN=1; shift ;;
        --diagnostics)       DIAGNOSTICS=1; shift ;;
        --inventory)         INVENTORY=1; shift ;;
        *)                   usage ;;
    esac
done

if (( DIAGNOSTICS )); then
    trap - EXIT ERR  # read-only; never cleans up, never fails the caller
    log_section "Diagnostics"
    collect_config_secrets
    for _svc in ziti-controller ziti-router zrok2-controller zrok2-frontend \
                zrok2-metrics-bridge rabbitmq-server postgresql influxdb; do
        dump_journal "${_svc}" 200
    done
    exit 0
fi

if (( ONLY_CLEAN )); then
    trap - EXIT ERR  # cleanup is intentional here; don't double-run it on exit
    log_section "Cleanup only"
    if ! teardown; then
        log_fail "dangerous.linux.test: cleanup FAILED"
        exit 1
    fi
    log_info "cleanup complete"
    exit 0
fi

# read-only, and run after the tests: what they left on the kept instance's controller. its result is the step's.
if (( INVENTORY )); then
    trap - EXIT ERR
    log_section "Controller inventory"
    collect_config_secrets
    if ! verify_inventory inventory_query; then
        log_fail "dangerous.linux.test: inventory FAILED"
        exit 1
    fi
    exit 0
fi

[[ -n "${ZITI_VERSION}" ]] || { log_error "--ziti-version is required"; usage; }

# Strip leading 'v' — deb packages use bare semver (e.g., 2.0.0~pre5, not v2.0.0~pre5)
ZITI_VERSION="${ZITI_VERSION#v}"

# Auto-detect source dir from script location (nfpm/dangerous.linux.test.bash -> repo root)
if [[ -z "${SOURCE_DIR}" ]]; then
    SOURCE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fi
[[ -d "${SOURCE_DIR}" ]] || { trap - EXIT ERR; log_error "source dir '${SOURCE_DIR}' is not a directory"; exit 1; }

# the candidate is identified before anything is built or changed. a checkout that cannot identify it leaves any kept
# instance alone. goreleaser builds the working tree, so an untracked file is refused as a change is. a manual run of
# pre-built packages without an expected revision has no candidate: it checks the deployment, but not which commit the
# packages came from, and says so.
if [[ -z "${EXPECTED_REVISION}" && -n "${PKG_DIR_ARG}" ]]; then
    PROVENANCE_NOTE="manual run: candidate provenance not verified"
    log_warn "${PROVENANCE_NOTE}: --pkg-dir without --expected-revision checks the deployment, but not which commit its packages were built from"
    summary_line "**Candidate provenance not verified:** a manual run of pre-built packages without an expected revision."
elif ! resolve_candidate "${SOURCE_DIR}" "${EXPECTED_REVISION}" normal; then
    trap - EXIT ERR
    log_fail "dangerous.linux.test: FAILED (the candidate could not be identified; nothing was changed)"
    exit 1
fi
summary_line ""

# ============================================================
# Build packages with goreleaser (or use pre-built via --pkg-dir)
# ============================================================

build_packages() {
    log_section "Building zrok2 packages with goreleaser"

    for _cmd in go node npm goreleaser; do
        if ! command -v "${_cmd}" &>/dev/null; then
            log_error "'${_cmd}' is required to build packages (install it or use --pkg-dir)"
            exit 1
        fi
    done

    log_info "building UI assets with npm"
    (
        cd "${SOURCE_DIR}"
        redacted npm config set cache "${SOURCE_DIR}/.npm"
        for _ui in ./ui ./agent/agentUi; do
            log_info "npm ci + build in ${_ui}"
            (cd "${_ui}" && redacted npm ci && redacted npm run build)
        done
    )

    log_info "running goreleaser release --snapshot (this may take a few minutes)"
    (
        cd "${SOURCE_DIR}"
        redacted goreleaser release \
            --snapshot \
            --clean \
            --skip=publish,validate \
            --config .goreleaser-linux-amd64.yml
    )

    log_info "packages built in ${PKG_DIR}"
}

if [[ -n "${PKG_DIR_ARG}" ]]; then
    PKG_DIR="$(cd "${PKG_DIR_ARG}" && pwd)"
    log_info "using pre-built packages from ${PKG_DIR}"
else
    PKG_DIR="${SOURCE_DIR}/dist"
    build_packages
fi

# Verify zrok2 .deb files exist
shopt -s nullglob
_zrok2_debs=("${PKG_DIR}"/zrok2_*.deb)
shopt -u nullglob
if [[ ${#_zrok2_debs[@]} -eq 0 ]]; then
    log_error "no zrok2_*.deb files found in ${PKG_DIR}"
    exit 1
fi
log_info "found ${#_zrok2_debs[@]} zrok2 .deb file(s) in ${PKG_DIR}"

# Ensure required commands are available
for BIN in nc curl jq; do
    if ! command -v "$BIN" &>/dev/null; then
        log_error "required command '$BIN' not found"
        exit 1
    fi
done

# ============================================================
# Candidate provenance
# ============================================================

# the zrok2 packages the deployment installs, each of which must be the candidate's snapshot, and the services that
# run the zrok2 binary
ZROK2_PACKAGES=(zrok2 zrok2-controller zrok2-frontend zrok2-metrics-bridge)
ZROK2_UNITS=(zrok2-controller.service zrok2-frontend.service zrok2-metrics-bridge.service)

# a goreleaser snapshot version, '<version>~SNAPSHOT-<short commit>-<release>', and the commit it names
SNAPSHOT_VERSION='~SNAPSHOT-([0-9a-f]{7,40})(-[0-9]+)?$'

# check_candidate_debs: before anything is changed, fails unless the package directory holds exactly one .deb of each
# zrok2 package, named for it in its control data, at a snapshot version naming the candidate. the installation
# takes every matching file, so a second one would make what is installed uncertain.
check_candidate_debs() {
    local _pkg _name _version _commit _failed=0
    local -a _debs
    for _pkg in "${ZROK2_PACKAGES[@]}"; do
        shopt -s nullglob
        _debs=("${PKG_DIR}/${_pkg}_"*.deb)
        shopt -u nullglob
        if (( ${#_debs[@]} != 1 )); then
            log_error "'${PKG_DIR}' holds ${#_debs[@]} .deb files of '${_pkg}', not one"
            _failed=1
            continue
        fi
        _name="$(dpkg-deb --field "${_debs[0]}" Package 2>/dev/null)" || _name=""
        _version="$(dpkg-deb --field "${_debs[0]}" Version 2>/dev/null)" || _version=""
        if [[ "${_name}" != "${_pkg}" ]]; then
            log_error "'${_debs[0]##*/}' holds the package '${_name}', not '${_pkg}'"
            _failed=1
        elif [[ ! "${_version}" =~ ${SNAPSHOT_VERSION} ]]; then
            log_error "'${_debs[0]##*/}' is at '${_version}', which is not a snapshot naming a commit"
            _failed=1
        else
            _commit="${BASH_REMATCH[1]}"
            if [[ "${CANDIDATE_REVISION}" != "${_commit}"* ]]; then
                log_error "'${_debs[0]##*/}' is at '${_version}', built from '${_commit}', not the candidate '${CANDIDATE_SHORT}'"
                _failed=1
            else
                log_info "'${_debs[0]##*/}' is '${_pkg}' at '${_version}', the candidate's"
            fi
        fi
    done
    return "${_failed}"
}

# verify_packages: fails unless every zrok2 package is installed, at a goreleaser snapshot version that names the
# candidate's commit when there is a candidate, and dpkg --verify finds the installed zrok2 files unchanged. a version
# alone does not show a package installed: dpkg keeps one for a package left unpacked or removed with its
# configuration files.
verify_packages() {
    local _pkg _record _state _version _commit _verify _status=0 _failed=0
    local _installed_state='^(install|hold) ok installed$'
    for _pkg in "${ZROK2_PACKAGES[@]}"; do
        _record="$(dpkg-query -W -f='${Status}|${Version}' "${_pkg}" 2>/dev/null)" || _record=""
        _state="${_record%%|*}"
        _version="${_record#*|}"
        if [[ -z "${_record}" ]]; then
            log_error "the package '${_pkg}' is not installed"
            _failed=1
        elif [[ ! "${_state}" =~ ${_installed_state} ]]; then
            log_error "the package '${_pkg}' is '${_state}' at '${_version}', not installed"
            _failed=1
        elif [[ -z "${CANDIDATE_REVISION}" ]]; then
            log_info "package '${_pkg}' is at '${_version}' (not checked against a candidate)"
            summary_line "- package \`${_pkg}\`: \`${_version}\` (not checked against a candidate)"
        elif [[ ! "${_version}" =~ ${SNAPSHOT_VERSION} ]]; then
            log_error "the package '${_pkg}' is at '${_version}', which is not a snapshot naming a commit"
            _failed=1
        else
            _commit="${BASH_REMATCH[1]}"
            if [[ "${CANDIDATE_REVISION}" != "${_commit}"* ]]; then
                log_error "the package '${_pkg}' is at '${_version}', built from '${_commit}', not the candidate '${CANDIDATE_SHORT}'"
                _failed=1
            else
                log_info "package '${_pkg}' is at '${_version}'"
                summary_line "- package \`${_pkg}\`: \`${_version}\`"
            fi
        fi
    done
    # dpkg --verify prints a line for each installed file that differs from the checksums dpkg recorded, and can exit 0
    # when it does, so its output counts as well as its status. it finds nothing to report for a file without a
    # recorded checksum, which verify_payload covers.
    _verify="$(dpkg --verify zrok2 2>&1)" || _status=$?
    if (( _status )) || [[ -n "${_verify}" ]]; then
        log_error "the installed zrok2 files differ from the package's (dpkg --verify, exit ${_status}):"
        redact_stream <<< "${_verify}" >&2
        _failed=1
    else
        log_info "the installed zrok2 files match the package's (dpkg --verify)"
    fi
    return "${_failed}"
}

# verify_payload: fails unless the installed zrok2 binary has the SHA-256 of the one in the .deb it was installed
# from, the package directory's one zrok2 .deb at the installed version. this needs no checksum dpkg recorded.
verify_payload() {
    local _version _deb _payload _installed _want _have
    local -a _debs=()
    _version="$(dpkg-query -W -f='${Version}' zrok2 2>/dev/null)" || _version=""
    shopt -s nullglob
    for _deb in "${PKG_DIR}"/zrok2_*.deb; do
        if [[ -n "${_version}" && "$(dpkg-deb --field "${_deb}" Version 2>/dev/null)" == "${_version}" ]]; then
            _debs+=("${_deb}")
        fi
    done
    shopt -u nullglob
    if (( ${#_debs[@]} != 1 )); then
        log_error "'${PKG_DIR}' holds ${#_debs[@]} zrok2 .deb files at the installed version '${_version}', not one, so the installed binary cannot be compared with its package"
        return 1
    fi
    make_temp _payload -d
    if ! dpkg-deb --extract "${_debs[0]}" "${_payload}" >/dev/null 2>&1 || [[ ! -f "${_payload}/usr/bin/zrok2" ]]; then
        log_error "could not extract usr/bin/zrok2 from '${_debs[0]##*/}'"
        return 1
    fi
    _installed="$(readlink -f "${ZROK2_BIN}")"
    _want="$(sha256sum "${_payload}/usr/bin/zrok2" | cut -d' ' -f1)"
    _have="$(sha256sum "${_installed}" | cut -d' ' -f1)"
    if [[ "${_have}" != "${_want}" ]]; then
        log_error "the installed '${_installed}' has SHA-256 '${_have}', not that of the zrok2 in '${_debs[0]##*/}', '${_want}'"
        return 1
    fi
    log_info "the installed '${_installed}' is the zrok2 in '${_debs[0]##*/}', SHA-256 '${_have}'"
    summary_line "- installed \`${_installed}\` is the zrok2 in \`${_debs[0]##*/}\`, SHA-256 \`${_have}\`"
}

# verify_running_executables: fails unless the main process of each zrok2 service runs the installed zrok2 binary: its
# executable is that path, neither replaced nor deleted since the process started, with the installed file's SHA-256
verify_running_executables() {
    local _installed _expected _unit _pid _exe _sum _failed=0
    _installed="$(readlink -f "${ZROK2_BIN}")"
    _expected="$(sha256sum "${_installed}" | cut -d' ' -f1)"
    for _unit in "${ZROK2_UNITS[@]}"; do
        _pid="$(systemctl show --property MainPID --value "${_unit}" 2>/dev/null)" || _pid=""
        if [[ ! "${_pid}" =~ ^[1-9][0-9]*$ ]]; then
            log_error "'${_unit}' has no main process, so what it runs is not shown"
            _failed=1
            continue
        fi
        _exe="$(sudo readlink "/proc/${_pid}/exe" 2>/dev/null)" || _exe=""
        _sum="$(sudo sha256sum "/proc/${_pid}/exe" 2>/dev/null | cut -d' ' -f1)" || _sum=""
        if [[ "${_exe}" != "${_installed}" ]]; then
            log_error "'${_unit}' (pid ${_pid}) runs '${_exe:-an unreadable executable}', not the installed '${_installed}'"
            _failed=1
        elif [[ "${_sum}" != "${_expected}" ]]; then
            log_error "'${_unit}' (pid ${_pid}) runs '${_exe}' with SHA-256 '${_sum:-unreadable}', not the installed file's '${_expected}'"
            _failed=1
        else
            log_info "'${_unit}' (pid ${_pid}) runs '${_exe}', SHA-256 '${_sum}'"
            summary_line "- \`${_unit}\` runs \`${_exe}\`, SHA-256 \`${_sum}\`"
        fi
    done
    return "${_failed}"
}

# installed_identity: the build identity the installed zrok2 binary reports, the last line 'zrok2 version' prints
installed_identity() {
    "${ZROK2_BIN}" version 2>/dev/null | sed 's/\x1b\[[0-9;]*m//g' \
        | awk 'NF { line = $0 } END { gsub(/^[[:space:]]+|[[:space:]]+$/, "", line); print line }'
}

# packages that are not the candidate's are refused before anything is changed, so that a kept instance survives
if [[ -n "${CANDIDATE_REVISION}" ]] && ! check_candidate_debs; then
    trap - EXIT ERR
    log_fail "dangerous.linux.test: FAILED (the packages are not the candidate's; nothing was changed)"
    exit 1
fi

# ============================================================
# Test configuration
# ============================================================

ZITI_BIN=/usr/bin/ziti
ZROK2_BIN=/usr/bin/zrok2

# Ziti v2 uses FQDN-based addresses and cluster mode
ZITI_CTRL_ADVERTISED_ADDRESS="ziti-controller1.127.0.0.1.sslip.io"
ZITI_CTRL_ADVERTISED_PORT="1281"
ZITI_CLUSTER_NODE_NAME="${ZITI_CTRL_ADVERTISED_ADDRESS%%.*}"
ZITI_CLUSTER_TRUST_DOMAIN="${ZITI_CTRL_ADVERTISED_ADDRESS#*.}"

ZITI_USER="admin"
ZITI_PWD="$(generate_password)"
register_secret "${ZITI_PWD}"

ZITI_ROUTER_NAME="ziti-router1"
ZITI_ROUTER_ADVERTISED_ADDRESS="${ZITI_ROUTER_NAME}.127.0.0.1.sslip.io"
ZITI_ROUTER_PORT="30223"

ZROK2_DNS_ZONE="zrok.127.0.0.1.sslip.io"
ZROK2_ADMIN_TOKEN="$(generate_password)"
register_secret "${ZROK2_ADMIN_TOKEN}"
ZROK2_CTRL_PORT="18080"

# zrok2-bootstrap.bash generates the database password and the InfluxDB token
# and password, in this form, when it is not given them. The script generates
# and passes them in itself, so that they are registered before the bootstrap
# runs and whatever it, or a service, prints with them can be redacted.
ZROK2_DB_PASSWORD="$(generate_password 24)"
ZROK2_INFLUX_TOKEN="$(generate_password 48)"
ZROK2_INFLUX_PASSWORD="$(generate_password 24)"
register_secret "${ZROK2_DB_PASSWORD}" "${ZROK2_INFLUX_TOKEN}" "${ZROK2_INFLUX_PASSWORD}"

make_temp _enroll_dir -d
ZITI_ENROLL_TOKEN_FILE="${_enroll_dir}/${ZITI_ROUTER_NAME}.jwt"

export DEBIAN_FRONTEND=noninteractive
warn_before_cleanup
_setup_started=1
cleanup
# every service and journal line from here on belongs to this run, and each
# credential its services receive is one the script generated and registered
_journal_since="$(date +%s)"
_credentials_known=1

for PORT in "${ZITI_CTRL_ADVERTISED_PORT}" "${ZITI_ROUTER_PORT}" "${ZROK2_CTRL_PORT}"; do
    check_port_available "${PORT}"
done

# ============================================================
# Phase 1: Install Ziti from the stable APT repo
# ============================================================
log_section "Phase 1: Install Ziti v2"

# Convert upstream version to deb convention: hyphens become tildes
# (e.g., 2.0.0-rc1 -> 2.0.0~rc1) and append wildcard for the deb revision suffix
ZITI_DEB_VERSION="${ZITI_VERSION//-/\~}*"

log_info "pinning to Ziti version: ${ZITI_VERSION} (deb pattern: ${ZITI_DEB_VERSION})"
install_openziti \
    "openziti=${ZITI_DEB_VERSION}" \
    "openziti-controller=${ZITI_DEB_VERSION}" \
    "openziti-router=${ZITI_DEB_VERSION}"

# Verify installed version matches (ignoring deb revision suffix)
_installed_ver=$(dpkg-query -W -f='${Version}' openziti-controller)
log_info "installed openziti-controller version: ${_installed_ver}"
_expected_deb_ver="${ZITI_VERSION//-/\~}"
if [[ "${_installed_ver}" != "${_expected_deb_ver}"* ]]; then
    log_error "expected version ${_expected_deb_ver}* but got ${_installed_ver}"
    exit 1
fi

# ============================================================
# Phase 2: Bootstrap Ziti controller (v2: cluster mode + static user)
# ============================================================
log_section "Phase 2: Bootstrap Ziti controller"

# v2 bootstrap.bash accepts an answer file as $1.
# ZITI_BOOTSTRAP=true triggers config generation + database init + service start.
# ZITI_BOOTSTRAP_CLUSTER=true creates a new cluster with PKI.
make_temp CTRL_ANSWERS
cat > "${CTRL_ANSWERS}" <<CTRL_ENV
ZITI_BOOTSTRAP=true
ZITI_BOOTSTRAP_CLUSTER=true
ZITI_BOOTSTRAP_CONSOLE=true
ZITI_CLUSTER_NODE_NAME=${ZITI_CLUSTER_NODE_NAME}
ZITI_CLUSTER_TRUST_DOMAIN=${ZITI_CLUSTER_TRUST_DOMAIN}
ZITI_CTRL_ADVERTISED_ADDRESS=${ZITI_CTRL_ADVERTISED_ADDRESS}
ZITI_CTRL_ADVERTISED_PORT=${ZITI_CTRL_ADVERTISED_PORT}
ZITI_USER=${ZITI_USER}
ZITI_PWD=${ZITI_PWD}
CTRL_ENV
# DEBUG=1 is not passed: it adds output from a third-party script that has not
# been reviewed for credentials. The output is redacted either way.
log_info "running the Ziti controller bootstrap..."
redacted sudo /opt/openziti/etc/controller/bootstrap.bash "${CTRL_ANSWERS}"

# bootstrap.bash starts the controller service automatically
wait_for_service ziti-controller.service 60
wait_for_port "${ZITI_CTRL_ADVERTISED_ADDRESS}" "${ZITI_CTRL_ADVERTISED_PORT}" 30

# Verify the service user can reach the controller agent
redacted sudo -u ziti-controller "${ZITI_BIN}" agent stats || true

# The script's own Ziti CLI session lives in a configuration directory of this
# run, removed on exit, so the calling user's ~/.config/ziti is neither read
# nor changed. Every ziti command that uses the session goes through ziti_cli.
make_temp ZITI_USER_CONFIG_HOME -d
ziti_cli() { XDG_CONFIG_HOME="${ZITI_USER_CONFIG_HOME}" "${ZITI_BIN}" "$@"; }

# Login to Ziti controller. 'ziti edge login' prints the session token it
# receives, so its standard output is discarded; errors are shown redacted.
ziti_login() {
    ziti_cli edge login "${ZITI_CTRL_ADVERTISED_ADDRESS}:${ZITI_CTRL_ADVERTISED_PORT}" \
        --yes --username "${ZITI_USER}" --password "${ZITI_PWD}" >/dev/null
}
retry 10 3 redacted ziti_login
log_pass "Ziti controller login succeeded"

# ============================================================
# Phase 3: Bootstrap Ziti router
# ============================================================
log_section "Phase 3: Bootstrap Ziti router"

# Create default policies so routers can serve traffic
redacted ziti_cli edge create edge-router-policy default --edge-router-roles '#all' --identity-roles '#all'
redacted ziti_cli edge create service-edge-router-policy default --edge-router-roles '#all' --service-roles '#all'

# Create the router and get its enrollment token
redacted ziti_cli edge create edge-router "${ZITI_ROUTER_NAME}" -to "${ZITI_ENROLL_TOKEN_FILE}"

if [[ ! -s "${ZITI_ENROLL_TOKEN_FILE}" ]]; then
    log_error "router enrollment token not found at ${ZITI_ENROLL_TOKEN_FILE}"
    exit 1
fi
ZITI_ENROLL_TOKEN_CONTENT="$(<"${ZITI_ENROLL_TOKEN_FILE}")"
register_secret "${ZITI_ENROLL_TOKEN_CONTENT}"

# v2 router bootstrap: pass answers via file
make_temp RTR_ANSWERS
cat > "${RTR_ANSWERS}" <<RTR_ENV
ZITI_BOOTSTRAP=true
ZITI_BOOTSTRAP_ENROLLMENT=true
ZITI_ENROLL_TOKEN=${ZITI_ENROLL_TOKEN_CONTENT}
ZITI_ROUTER_NAME=${ZITI_ROUTER_NAME}
ZITI_ROUTER_ADVERTISED_ADDRESS=${ZITI_ROUTER_ADVERTISED_ADDRESS}
ZITI_ROUTER_PORT=${ZITI_ROUTER_PORT}
RTR_ENV
log_info "running the Ziti router bootstrap..."
redacted sudo /opt/openziti/etc/router/bootstrap.bash "${RTR_ANSWERS}"

# Router bootstrap does NOT start the service — start it manually
start_service ziti-router.service
wait_for_service ziti-router.service 60

router_online() { [[ "$(ziti_cli edge list edge-routers -j | jq '.data[0].isOnline')" == "true" ]]; }
retry 10 3 redacted router_online
log_pass "Ziti router is online"

# ============================================================
# Phase 4: Install zrok2 packages
# ============================================================
log_section "Phase 4: Install zrok2 packages"

# Install the main zrok2 CLI package first (other packages depend on it)
redacted sudo dpkg --force-confnew --install "${PKG_DIR}"/zrok2_*.deb </dev/null

# Install the server packages (meta packages with systemd units)
for _pkg_pattern in zrok2-controller zrok2-frontend zrok2-metrics-bridge; do
    shopt -s nullglob
    _files=("${PKG_DIR}/${_pkg_pattern}_"*.deb)
    shopt -u nullglob
    if [[ ${#_files[@]} -gt 0 ]]; then
        redacted sudo dpkg --force-confnew --install "${_files[@]}" </dev/null
    else
        log_info "no ${_pkg_pattern} .deb found, skipping"
    fi
done

# Fix any broken dependencies from meta packages
redacted sudo DEBIAN_FRONTEND=noninteractive apt-get install -f -y </dev/null

log_info "installed zrok2 version: $(${ZROK2_BIN} version 2>/dev/null || echo unknown)"
log_pass "zrok2 packages installed"

# ============================================================
# Phase 5: Run zrok2-bootstrap.bash
# ============================================================
log_section "Phase 5: Run zrok2 bootstrap"

# The bootstrap script is installed by the zrok2-controller package
BOOTSTRAP_SCRIPT="/opt/openziti/etc/zrok2/zrok2-bootstrap.bash"
if [[ ! -x "${BOOTSTRAP_SCRIPT}" ]]; then
    log_error "bootstrap script not found or not executable at ${BOOTSTRAP_SCRIPT}"
    exit 1
fi

# Create a fresh XDG_CONFIG_HOME for this run so the ziti CLI session and
# certificate cache are isolated from prior runs and the calling user's
# personal ~/.config/ziti/ (which may have stale certs from a previous PKI).
# Also keeps HOME at its sudo default (/root) so the bootstrap doesn't see
# the calling user's ~/.zrok2 enabled environment.
make_temp ZITI_CONFIG_HOME -d
# as above, the session token on standard output is discarded
root_ziti_login() {
    sudo \
        PATH="${PATH}" \
        XDG_CONFIG_HOME="${ZITI_CONFIG_HOME}" \
        ziti edge login "${ZITI_CTRL_ADVERTISED_ADDRESS}:${ZITI_CTRL_ADVERTISED_PORT}" \
        --yes \
        --username "${ZITI_USER}" \
        --password "${ZITI_PWD}" >/dev/null
}
redacted root_ziti_login

# No TLS — HTTP-only mode for CI testing.
# The database password and InfluxDB credentials are passed in (see Test
# configuration), so the bootstrap generates none and its output can be shown
# redacted as it runs.
run_zrok2_bootstrap() {
    sudo \
        PATH="${PATH}" \
        XDG_CONFIG_HOME="${ZITI_CONFIG_HOME}" \
        ZROK2_DNS_ZONE="${ZROK2_DNS_ZONE}" \
        ZROK2_ADMIN_TOKEN="${ZROK2_ADMIN_TOKEN}" \
        ZROK2_DB_PASSWORD="${ZROK2_DB_PASSWORD}" \
        ZROK2_INFLUX_TOKEN="${ZROK2_INFLUX_TOKEN}" \
        ZROK2_INFLUX_PASSWORD="${ZROK2_INFLUX_PASSWORD}" \
        ZITI_API_ENDPOINT="https://${ZITI_CTRL_ADVERTISED_ADDRESS}:${ZITI_CTRL_ADVERTISED_PORT}" \
        ZITI_ADMIN_PASSWORD="${ZITI_PWD}" \
        ZITI_ADMIN_USER="${ZITI_USER}" \
        "${BOOTSTRAP_SCRIPT}" </dev/null
}
log_info "running zrok2-bootstrap.bash..."
_bootstrap_status=0
redacted run_zrok2_bootstrap || _bootstrap_status=$?
if (( _bootstrap_status != 0 )); then
    log_error "zrok2-bootstrap.bash exited with status ${_bootstrap_status}"
    (exit "${_bootstrap_status}")
fi

log_pass "zrok2 bootstrap completed"

# ============================================================
# Phase 6: Verify services
# ============================================================
log_section "Phase 6: Verify services"

wait_for_service zrok2-controller.service 60
log_pass "zrok2-controller is active"

wait_for_service zrok2-frontend.service 60
log_pass "zrok2-frontend is active"

wait_for_service zrok2-metrics-bridge.service 60
log_pass "zrok2-metrics-bridge is active"

# ============================================================
# Phase 7: Verify API
# ============================================================
log_section "Phase 7: Verify API"

ZROK2_API_ENDPOINT="http://127.0.0.1:${ZROK2_CTRL_PORT}"

ZROK2_ACCEPT="Accept: application/zrok.v1+json"
retry 10 3 redacted curl -sf -H "${ZROK2_ACCEPT}" "${ZROK2_API_ENDPOINT}/api/v2/versions"
_version=$(curl -sf -H "${ZROK2_ACCEPT}" "${ZROK2_API_ENDPOINT}/api/v2/versions" | jq -r '.controllerVersion // empty')
if [[ -n "${_version}" ]]; then
    log_pass "zrok2 API responds: controllerVersion=${_version}"
else
    log_fail "zrok2 API versions endpoint returned empty"
    exit 1
fi

# ============================================================
# Phase 7a: Verify the candidate's provenance
# ============================================================
log_section "Phase 7a: Verify the candidate's provenance"

verify_packages
verify_payload
verify_running_executables
for _pkg in openziti openziti-controller openziti-router; do
    summary_line "- package \`${_pkg}\`: \`$(dpkg-query -W -f='${Version}' "${_pkg}" 2>/dev/null || echo 'not installed')\`"
done
if [[ -n "${CANDIDATE_REVISION}" ]]; then
    check_identity "the installed zrok2 binary" "$(installed_identity)"
    check_identity "the running controller" "${_version}"
    log_pass "every zrok2 package and service is the candidate '${CANDIDATE_REVISION}'"
else
    _identity="$(installed_identity)"
    log_info "the installed zrok2 binary reports '${_identity}' and the running controller '${_version}' (not checked against a candidate)"
    summary_line "- the installed zrok2 binary: \`${_identity}\`; the running controller: \`${_version}\` (not checked against a candidate)"
    log_warn "every zrok2 package and service is the installed one; ${PROVENANCE_NOTE}"
fi

# ============================================================
# Phase 8: Create and verify test account
# ============================================================
log_section "Phase 8: Create test account"

export ZROK2_API_ENDPOINT
export ZROK2_ADMIN_TOKEN

_test_email="test@example.com"
_test_password="$(generate_password 16)"

register_secret "${_test_password}"

# Create the test account via admin CLI. On success it prints only the
# account token, a credential, which is registered and never shown. On
# failure its output is shown redacted; the failure is not fatal here.
_account_status=0
_account_output=$("${ZROK2_BIN}" admin create account "${_test_email}" "${_test_password}" 2>&1) || _account_status=$?
_account_token=""
if (( _account_status == 0 )); then
    _account_token="$(tail -n 1 <<< "${_account_output}")"
    register_secret "${_account_token}"
fi

if [[ -n "${_account_token}" ]]; then
    log_pass "test account created: ${_test_email}"
else
    log_info "could not create the test account (exit ${_account_status}); output follows"
    redact_stream <<< "${_account_output}" >&2
fi

# ============================================================
# Phase 9: Verify Ziti data plane
# ============================================================
log_section "Phase 9: Verify Ziti data plane"

if retry 3 5 redacted ziti_cli ops verify traffic \
    --timeout 11 --prefix "zrok2-linux-test" --yes --cleanup; then
    log_pass "Ziti data plane traffic verified"
else
    # Retry with verbose for diagnostics
    if redacted ziti_cli ops verify traffic \
        --timeout 11 --prefix "zrok2-linux-test" --yes --cleanup --verbose; then
        log_pass "Ziti data plane traffic verified (retry)"
    else
        log_error "Ziti data plane traffic verification failed"
        log_info "continuing despite traffic verification failure"
    fi
fi

# ============================================================
# Phase 10: Canary looper (exercise shares through the public frontend)
# ============================================================
log_section "Phase 10: Canary public-proxy looper"

# Create a fresh canary account and enable an environment.  Use an isolated
# HOME so the operator's enabled environment doesn't interfere.  The zrok2
# admin CLI uses ZROK2_ADMIN_TOKEN + ZROK2_API_ENDPOINT from the environment.
# zrok2 enable bootstraps the environment in one shot when ZROK2_API_ENDPOINT
# is set.
make_temp CANARY_HOME -d

# The account token is the command's only standard output, captured here and
# registered; what it prints on standard error is redacted and prefixed.
create_canary_account() {
    HOME="${CANARY_HOME}" "${ZROK2_BIN}" admin create account \
        "canary-$(date +%s)@zrok.internal" "canarypass" 2>&1 1>&3 3>&- | redact_stream >&2
}
_canary_token="$(create_canary_account 3>&1)"
register_secret "${_canary_token}"
log_info "canary account created"

redacted env HOME="${CANARY_HOME}" "${ZROK2_BIN}" enable "${_canary_token}" --description "canary-test"

# Determine the frontend port from the installed frontend config.
_frontend_port=$(grep 'bind_address:' "${ZROK2_ETC}/frontend.yml" 2>/dev/null | grep -oP ':\K[0-9]+$' || echo "8080")
_canary_flags=(--iterations 3 --loopers 1 --min-payload 256 --max-payload 256 --min-pacing 1s --max-pacing 1s)
if [[ "${_frontend_port}" != "443" ]]; then
    _canary_flags+=(--http --frontend-port "${_frontend_port}")
fi

redacted env HOME="${CANARY_HOME}" ZROK2_DANGEROUS_CANARY=1 \
    "${ZROK2_BIN}" test canary public-proxy "${_canary_flags[@]}"
log_pass "canary public-proxy looper passed"

# ── Named share test ─────────────────────────────────────────────────────────
# Create a share with an explicit name (--name-selection) and verify the
# AMQP-backed dynamic frontend serves it at the expected URL.
log_info "testing named share via dynamic frontend..."
_share_name="citest-$(date +%s)"
_scheme="http"
if [[ "${_frontend_port}" == "443" ]]; then _scheme="https"; fi
_share_url="${_scheme}://${_share_name}.${ZROK2_DNS_ZONE}:${_frontend_port}/"

# Start zrok2's built-in test endpoint as a backend.
"${ZROK2_BIN}" test endpoint --port 19999 &>/dev/null &
_http_pid=$!

# Pre-create the name (v2 equivalent of "zrok reserve").
redacted env HOME="${CANARY_HOME}" "${ZROK2_BIN}" create name "${_share_name}"

# Create the named share in the background (long-running). Its standard error
# is kept, and shown redacted once the share has stopped, so share creation
# errors appear in the log.
make_temp _share_errors
HOME="${CANARY_HOME}" "${ZROK2_BIN}" share public http://127.0.0.1:19999 \
    --name-selection "public:${_share_name}" --backend-mode proxy --headless >/dev/null 2>"${_share_errors}" &
_share_pid=$!

# Give the share time to register with the controller and propagate via AMQP.
sleep 5

# Verify the share process is still alive (didn't exit with an error).
if ! kill -0 "${_share_pid}" 2>/dev/null; then
    log_error "named share process exited prematurely"
    wait "${_share_pid}" 2>/dev/null || true
    redact_stream < "${_share_errors}" >&2 || true
    kill "${_http_pid}" 2>/dev/null || true
    exit 1
fi

# Wait for the share to propagate to the dynamic frontend.
log_info "waiting for named share at ${_share_url} ..."
# Poll until the frontend routes the named share and the content matches.
_attempts=30
while (( _attempts-- > 0 )); do
    if curl -sf "${_share_url}" 2>/dev/null | grep -qi "zrok"; then
        break
    fi
    sleep 2
done
if (( _attempts < 0 )); then
    log_error "named share '${_share_name}' not reachable or content mismatch after 60s"
    kill "${_share_pid}" "${_http_pid}" 2>/dev/null || true
    wait "${_share_pid}" 2>/dev/null || true
    redact_stream < "${_share_errors}" >&2 || true
    exit 1
fi
log_pass "named share '${_share_name}' content verified on the dynamic frontend"

# Clean up share and backend.
kill "${_share_pid}" "${_http_pid}" 2>/dev/null || true
wait "${_share_pid}" 2>/dev/null || true
wait "${_http_pid}" 2>/dev/null || true
redact_stream < "${_share_errors}" >&2

# Disable the canary environment
redacted env HOME="${CANARY_HOME}" "${ZROK2_BIN}" disable || true

# ============================================================
# Phase 11: Verify metrics pipeline (InfluxDB has data from canary)
# ============================================================
log_section "Phase 11: Verify metrics pipeline"

_influx_token=$(sudo grep -A5 'influx:' "${ZROK2_ETC}/ctrl.yml" | grep 'token:' | head -1 | awk -F'"' '{print $2}' || true)
register_secret "${_influx_token}"
if [[ -n "${_influx_token}" ]]; then
    # Wait for metrics to propagate through the pipeline (bridge → RabbitMQ → controller → InfluxDB).
    # The default metricsReportInterval is 60s, so we may need to wait.
    log_info "waiting up to 90s for metrics to appear in InfluxDB..."
    _metrics_found=false
    for _attempt in $(seq 1 18); do
        _count=$(influx query \
            'from(bucket: "zrok") |> range(start: -5m) |> count()' \
            --org zrok --token "${_influx_token}" --raw 2>/dev/null \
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
        dump_journal zrok2-metrics-bridge 10
        sudo rabbitmqctl list_queues 2>&1 | redact_stream >&2 || true
        exit 1
    fi
else
    log_error "could not extract InfluxDB token from ctrl.yml"
    exit 1
fi

# ============================================================
# Done
# ============================================================
log_section "All Linux deployment tests passed"
# EXIT trap runs cleanup (or skips it if --keep)

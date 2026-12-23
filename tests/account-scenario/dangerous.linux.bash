#!/usr/bin/env bash

# Run the account and mail scenario against the controller that nfpm/dangerous.linux.test.bash --keep left running.
#
# It reconfigures that disposable controller for this run alone. Its mail goes to a local SMTP sink, over STARTTLS
# with a certificate from an authority generated here, which only the controller service is told to trust
# (SSL_CERT_FILE, in a systemd drop-in; Go still reads the system's certificate directories), and with AUTH PLAIN
# credentials generated here. Invitations are open. Limits are enforced with a bandwidth warning at a total of 1 MiB
# an hour and no hard limit or resource limit. The controller restarts once. Then TestAccountScenario
# (tests/account-scenario), which runs the sink, registers a synthetic account, resets its password and drives a
# bandwidth warning; its go test -json results pass through check-results.py, which fails on no test, any skip, any
# failure or an incomplete result. Production defaults, the bootstrap and certificate verification are unchanged.
#
# Usage:
#   dangerous.linux.bash --disposable-instance     run the scenario; nothing changes without the flag
#   dangerous.linux.bash --render-config < ctrl.yml
#                                                  print the configuration it would install, and exit; reads the SMTP
#                                                  password from ZROK2_ACCOUNTS_SMTP_PASSWORD
#
# Environment: ZROK2_API_ENDPOINT and ZROK2_FRONTEND_PORT (the instance's), RESULTS (the results file), and on a
# runner GITHUB_ACTIONS and GITHUB_STEP_SUMMARY.
#
# Credentials: the SMTP password and both account passwords are generated here, registered for masking on a runner
# before anything uses them, and redacted from the results. The controller configuration, which holds the
# instance's own credentials, is never printed. On failure the script shows the controller unit's state, and only
# those lines of its journal since the restart that concern sending mail or enforcement and name no token, password
# or secret, because the controller logs registration and reset tokens. The scenario's own report, its redacted record
# of each step, is shown passed or failed.
#
# Clean up: the drop-in and the temporary directory are removed on exit, passed or failed. The configuration and the
# authority's certificate in /etc/zrok2 go with the instance's tear down. The synthetic account is retained, as the
# inventory's 'scenario' class; its environment and share are released by the scenario.

set -o errexit
set -o nounset
set -o pipefail

ZROK2_ETC=/etc/zrok2
DROPIN_DIR=/etc/systemd/system/zrok2-controller.service.d

SMTP_HOST=127.0.0.1
SMTP_PORT=2587
SMTP_USERNAME=account-scenario
MAIL_FROM=account-scenario@zrok.internal
WARNING_BYTES=1048576
WARNING_PERIOD=1h
NAMESPACE=public

CONFIG_MARK="# account scenario: this run's mail sink, open invitations, and a bandwidth warning with no hard limit"

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "${here}/../.." && pwd)"

log() { printf 'account scenario: %s\n' "$*"; }

# show <redacted text...>: prints third-party lines prefixed, so that none acts as a workflow command, with every
# carriage return a line break and every generated credential replaced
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

_secrets=()

# register_secret: remembers a generated credential, and on a runner masks it before anything uses it
register_secret() {
    _secrets+=("$1")
    if [[ "${GITHUB_ACTIONS:-}" == "true" ]]; then
        printf '::add-mask::%s\n' "$1"
    fi
}

# render_config: the controller configuration on standard input, with its top-level email, invites and limits blocks
# replaced by the scenario's, and its trailing blank lines dropped, so that rendering it again changes nothing. zrok2-bootstrap.bash writes each as a block under a key at the start of a line. a
# configuration that holds one in another form keeps it, and the controller then refuses to start on the duplicate
# key, which fails the run rather than letting it pass on a configuration it did not set.
render_config() {
    awk -v mark="${CONFIG_MARK}" '
        $0 == mark { next }
        /^[^[:space:]#]/ { key = $0; sub(/:.*/, "", key); skip = (key == "email" || key == "invites" || key == "limits") }
        skip { next }
        /^[[:space:]]*$/ { blanks = blanks $0 "\n"; next }
        { printf "%s", blanks; blanks = ""; print }
    '
    cat <<EOF

${CONFIG_MARK}
email:
  host: ${SMTP_HOST}
  port: ${SMTP_PORT}
  username: ${SMTP_USERNAME}
  password: "${SMTP_PASSWORD}"
  from: "zrok <${MAIL_FROM}>"

invites:
  invites_open: true

limits:
  environments: -1
  shares: -1
  reserved_shares: -1
  unique_names: -1
  share_frontends: -1
  bandwidth:
    period: ${WARNING_PERIOD}
    warning:
      rx: -1
      tx: -1
      total: ${WARNING_BYTES}
    limit:
      rx: -1
      tx: -1
      total: -1
  enforcing: true
  cycle: 5m
EOF
}

case "${1:-}" in
    --render-config)
        SMTP_PASSWORD="${ZROK2_ACCOUNTS_SMTP_PASSWORD:?ZROK2_ACCOUNTS_SMTP_PASSWORD must hold the SMTP password}"
        render_config
        exit 0 ;;
    --disposable-instance)
        ;;
    *)
        echo "usage: dangerous.linux.bash --disposable-instance | --render-config < ctrl.yml" >&2
        echo "this reconfigures and restarts the zrok2 controller on this host; run it only against a disposable instance" >&2
        exit 2 ;;
esac

# no apostrophe in these messages: within a double-quoted expansion one opens a quote, joining the two guards into one
: "${ZROK2_API_ENDPOINT:?ZROK2_API_ENDPOINT must name the controller of the instance}"
: "${ZROK2_FRONTEND_PORT:?ZROK2_FRONTEND_PORT must name the public frontend port of the instance}"
RESULTS="${RESULTS:-${RUNNER_TEMP:-/tmp}/account-scenario.json}"

workdir="$(mktemp -d "${RUNNER_TEMP:-/tmp}/account-scenario.XXXXXX")"
dropin="${DROPIN_DIR}/account-scenario.conf"
dropin_installed=0
restart_mark=""

cleanup() {
    local _status=$?
    if (( dropin_installed )); then
        if ! { sudo rm -f "${dropin}" && sudo systemctl daemon-reload; }; then
            log "could not remove the drop-in '${dropin}'"
            _status=1
        fi
    fi
    rm -rf "${workdir}"
    exit "${_status}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# quietly <what> <command...>: runs a command whose output carries no credential, and shows that output only when
# it fails. a command that would echo a credential, such as tee, goes through install_file instead.
quietly() {
    local _what="$1" _status=0
    shift
    "$@" > "${workdir}/command.log" 2>&1 || _status=$?
    if (( _status )); then
        log "${_what} failed (exit ${_status}):"
        show < "${workdir}/command.log"
        return "${_status}"
    fi
}

# install_file <source> <destination>: writes the file with sudo through tee, which keeps the destination's owner and
# mode; tee's copy of the content, which may hold credentials, is discarded, and only its errors are shown
install_file() {
    local _status=0
    sudo tee "$2" < "$1" > /dev/null 2> "${workdir}/command.log" || _status=$?
    if (( _status )); then
        log "writing '$2' failed (exit ${_status}):"
        show < "${workdir}/command.log"
        return "${_status}"
    fi
}

# show_controller: the controller unit's state and, from its journal since the restart, the lines about mail and
# enforcement alone, leaving out any that names a token, a password or a secret
show_controller() {
    log "the controller's state:"
    sudo systemctl show zrok2-controller --property ActiveState,SubState,Result,ExecMainStatus 2>&1 | show || true
    [[ -n "${restart_mark}" ]] || return 0
    log "the controller's journal since the restart, mail and enforcement lines alone:"
    sudo journalctl -u zrok2-controller --since "@${restart_mark}" --no-pager -o cat 2>&1 \
        | grep -E 'sending|email sent|enforc|exceeded limit|limit warning|relaxing' \
        | grep -viE 'token|passw|secret' \
        | tail -n 40 | show || true
}

# the credentials, generated where the bootstrap would: each account password also meets the controller's rules
SMTP_PASSWORD="$(openssl rand -hex 24)"
register_secret "${SMTP_PASSWORD}"
ACCOUNT_PASSWORD="$(openssl rand -hex 12)Aa1!"
register_secret "${ACCOUNT_PASSWORD}"
NEW_PASSWORD="$(openssl rand -hex 12)Bb2@"
register_secret "${NEW_PASSWORD}"

# the sink's authority and certificate, for the address the controller dials; the authority's key is removed as
# soon as the certificate is issued
quietly "creating the sink's authority" openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -days 1 -subj "/CN=zrok account scenario mail authority" \
    -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign" \
    -keyout "${workdir}/ca.key" -out "${workdir}/ca.pem"
quietly "creating the sink's key" openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -subj "/CN=${SMTP_HOST}" -keyout "${workdir}/server.key" -out "${workdir}/server.csr"
printf 'basicConstraints=CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=serverAuth\nsubjectAltName=IP:%s\n' \
    "${SMTP_HOST}" > "${workdir}/server.ext"
quietly "issuing the sink's certificate" openssl x509 -req -in "${workdir}/server.csr" -CA "${workdir}/ca.pem" \
    -CAkey "${workdir}/ca.key" -set_serial 2 -days 1 -extfile "${workdir}/server.ext" -out "${workdir}/server.pem"
rm -f "${workdir}/ca.key" "${workdir}/server.csr"

# the controller's configuration, read and rewritten with sudo, through files in the private temporary directory
if ! sudo cat "${ZROK2_ETC}/ctrl.yml" > "${workdir}/ctrl.yml.kept" 2>/dev/null; then
    log "could not read the controller configuration '${ZROK2_ETC}/ctrl.yml'; is the Linux instance kept?"
    exit 1
fi
render_config < "${workdir}/ctrl.yml.kept" > "${workdir}/ctrl.yml"
quietly "installing the sink's authority" sudo install -m 0644 "${workdir}/ca.pem" "${ZROK2_ETC}/account-scenario-ca.pem"
install_file "${workdir}/ctrl.yml" "${ZROK2_ETC}/ctrl.yml"
rm -f "${workdir}/ctrl.yml.kept" "${workdir}/ctrl.yml"

quietly "creating the drop-in directory" sudo mkdir -p "${DROPIN_DIR}"
dropin_installed=1
printf '[Service]\nEnvironment=SSL_CERT_FILE=%s\n' "${ZROK2_ETC}/account-scenario-ca.pem" > "${workdir}/dropin.conf"
install_file "${workdir}/dropin.conf" "${dropin}"
quietly "reloading systemd" sudo systemctl daemon-reload
restart_mark="$(date +%s)"
if ! quietly "restarting the controller" sudo systemctl restart zrok2-controller; then
    show_controller
    exit 1
fi
log "the controller restarted with mail to '${SMTP_HOST}:${SMTP_PORT}', open invitations, and a warning at '${WARNING_BYTES}' bytes per '${WARNING_PERIOD}'"

export ZROK2_API_ENDPOINT ZROK2_FRONTEND_PORT
export ZROK2_ACCOUNTS_NAMESPACE="${NAMESPACE}"
export ZROK2_ACCOUNTS_SMTP_ADDRESS="${SMTP_HOST}:${SMTP_PORT}"
export ZROK2_ACCOUNTS_SMTP_USERNAME="${SMTP_USERNAME}"
export ZROK2_ACCOUNTS_SMTP_PASSWORD="${SMTP_PASSWORD}"
export ZROK2_ACCOUNTS_SMTP_CA="${workdir}/ca.pem"
export ZROK2_ACCOUNTS_SMTP_CERT="${workdir}/server.pem"
export ZROK2_ACCOUNTS_SMTP_KEY="${workdir}/server.key"
export ZROK2_ACCOUNTS_MAIL_FROM="${MAIL_FROM}"
export ZROK2_ACCOUNTS_PASSWORD="${ACCOUNT_PASSWORD}"
export ZROK2_ACCOUNTS_NEW_PASSWORD="${NEW_PASSWORD}"
export ZROK2_ACCOUNTS_WARNING_BYTES="${WARNING_BYTES}"
export ZROK2_ACCOUNTS_WARNING_PERIOD="${WARNING_PERIOD}"
export ZROK2_ACCOUNTS_REPORT="${workdir}/report.txt"

cd "${repo}"
status=0
go test ./tests/account-scenario/ -run '^TestAccountScenario$' -count=1 -timeout 9m -json > "${RESULTS}" || status=$?
checked=0
python3 tests/integration-workflow/check-results.py --format gotest --exit-status "${status}" \
    --summary "${GITHUB_STEP_SUMMARY:-/dev/null}" --redact-env ZROK2_ACCOUNTS_SMTP_PASSWORD \
    --redact-env ZROK2_ACCOUNTS_PASSWORD --redact-env ZROK2_ACCOUNTS_NEW_PASSWORD "${RESULTS}" || checked=$?
if [[ -s "${ZROK2_ACCOUNTS_REPORT}" ]]; then
    log "what the scenario observed:"
    show < "${ZROK2_ACCOUNTS_REPORT}"
fi
if (( checked )); then
    show_controller
    log "FAILED"
    exit 1
fi
log "PASSED"

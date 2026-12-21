# shared by the fake commands of the deployment script tests (deploy_test.go). nothing here touches the host: the
# fakes record what they were asked in FAKE_STATE and answer from synthetic data.
#
#   FAKE_STATE   the test's record directory
#   FAKE_STDOUT  the file receiving the script's standard output, read to see what it registered for masking
#   FAKE_MASKED  values earlier steps of the job registered, one '::add-mask::' line each (optional)
#   FAKE_FAIL    comma-separated points at which a fake fails
#   FAKE_ETC     stands in for /etc/zrok2
#
# every synthetic credential contains SYNTHSECRET, so a test can find any of them in any output. fakes print
# credentials only where the script claims to protect the output (container logs, journals, bootstrap output, ziti
# login and the other commands it runs redacted), so that a leak there shows; elsewhere they behave like the real
# commands, which print none. a service's log carries every credential the service was given, kept in
# $FAKE_STATE/service-secrets, so that a log shown when the script cannot know them all leaks one.

fake_record() { printf '%s\n' "$*" >> "${FAKE_STATE}/calls"; }

fake_fails() { [[ ",${FAKE_FAIL:-}," == *",$1,"* ]]; }

fake_digest() { printf '%s' "$1" | sha256sum | cut -d' ' -f1; }

# the next value of a per-name counter, starting at 1
fake_next() {
    local f="${FAKE_STATE}/counter-$1" n=0
    [[ -f "${f}" ]] && n="$(<"${f}")"
    n=$(( n + 1 ))
    printf '%s' "${n}" > "${f}"
    printf '%s' "${n}"
}

# fake_registered <value> [attempts]: whether the value was registered for masking, in this step's output or an
# earlier step's. output relayed through a pipe arrives late, so a consumer may wait for it briefly.
fake_registered() {
    local value="$1" attempts="${2:-1}" i files=("${FAKE_STDOUT}")
    [[ -n "${FAKE_MASKED:-}" ]] && files+=("${FAKE_MASKED}")
    for (( i = 0; i < attempts; i++ )); do
        if grep -qxF -- "::add-mask::${value}" "${files[@]}" 2>/dev/null; then
            return 0
        fi
        command -p sleep 0.05
    done
    return 1
}

# fake_consume <label> <value> [attempts]: records that a consumer received a credential, as a digest, and on a
# runner whether it had been registered for masking when it was used
fake_consume() {
    local label="$1" value="$2"
    printf '%s=%s\n' "${label}" "$(fake_digest "${value}")" >> "${FAKE_STATE}/consumed"
    if [[ "${GITHUB_ACTIONS:-}" == "true" ]] && ! fake_registered "${value}" "${3:-1}"; then
        printf '%s\n' "${label}" >> "${FAKE_STATE}/unregistered"
    fi
}

# fake_service_log <value...>: records credentials a service was given, which its log will carry from then on
fake_service_log() {
    local v
    for v in "$@"; do
        [[ -n "${v}" ]] && printf '%s\n' "${v}" >> "${FAKE_STATE}/service-secrets"
    done
    return 0
}

# the credentials the services' logs carry
fake_service_secrets() {
    [[ -f "${FAKE_STATE}/service-secrets" ]] || return 0
    sort -u "${FAKE_STATE}/service-secrets"
}

# lines a careless service or tool might print: the values given, a ziti session token and an enrollment JWT
fake_leak() {
    local v
    for v in "$@"; do
        [[ -n "${v}" ]] && printf 'leak: credential %s in a log line\n' "${v}"
    done
    printf 'Token: SYNTHSECRET-session-%s\n' "$(fake_next session)"
    printf 'enrolling with eyJSYNTHSECRETjwt.eyJzdWIiOiJyb3V0ZXIifQ.c2lnbmF0dXJl\n'
}

# harmless log lines that would act as workflow commands if the scripts showed them as they are: one at the start of a
# line, one after a carriage return, where a runner starts a new line, in a CRLF line, and one in the legacy form,
# which a runner finds anywhere in a line. every source whose output the scripts show prints them: diagnostics (a
# journal, a container's log, a broker's queue listing) and the commands they run (the bootstraps, the canary,
# account creation, the named share and the others), so that output reaching the log unprefixed or undefused shows.
fake_command_line() {
    printf '::warning::SYNTHCOMMAND a log line acting as a workflow command\n'
    printf 'progress 50%%\r::warning::SYNTHCOMMAND after a carriage return\r\n'
    printf 'a legacy ##[warning]SYNTHCOMMAND inside a line\n'
}

# the build identity of the installed zrok2 binary: FAKE_ZROK2_IDENTITY, or what the fake dpkg installed
fake_installed_identity() {
    if [[ -n "${FAKE_ZROK2_IDENTITY:-}" ]]; then
        printf '%s' "${FAKE_ZROK2_IDENTITY}"
    elif [[ -f "${FAKE_STATE}/zrok2-identity" ]]; then
        cat "${FAKE_STATE}/zrok2-identity"
    else
        printf 'v2.0.x [developer build]'
    fi
}

# the version the running controller reports: FAKE_CONTROLLER_VERSION, or the build identity of the image its
# container runs (the fake docker), or of the installed binary its service runs
fake_controller_version() {
    if [[ -n "${FAKE_CONTROLLER_VERSION:-}" ]]; then
        printf '%s' "${FAKE_CONTROLLER_VERSION}"
    elif [[ -f "${FAKE_STATE}/controller-version" ]]; then
        cat "${FAKE_STATE}/controller-version"
    else
        fake_installed_identity
    fi
}

# the zrok2 services' main processes, unless FAKE_FAIL 'no-pid-<unit>' leaves one without
fake_units=(zrok2-controller.service zrok2-frontend.service zrok2-metrics-bridge.service)
fake_main_pid() {
    local i
    for i in "${!fake_units[@]}"; do
        if [[ "${fake_units[i]}" == "$1" ]]; then
            if fake_fails "no-pid-$1"; then echo 0; else echo $(( 4101 + i )); fi
            return 0
        fi
    done
    echo 0
}

# fake_proc_exe <readlink|sha256sum> <pid>: a zrok2 service's executable, as /proc/<pid>/exe shows it: the installed
# zrok2 binary, which in these tests is the fake zrok2 itself, unless FAKE_RUNNING_EXE names the unit with 'other' (a
# different file), 'copy' (the same content at another path), 'deleted' (the binary replaced on disk since the process
# started) or 'differs' (the same path with other content, as a service in its own mount namespace may see)
fake_proc_exe() {
    local unit kind path sum bin
    bin="$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/bin"
    if (( $2 < 4101 || $2 >= 4101 + ${#fake_units[@]} )); then
        echo "${1}: /proc/$2/exe: No such file or directory" >&2
        return 1
    fi
    unit="${fake_units[$2 - 4101]}"
    kind="$(tr ',' '\n' <<< "${FAKE_RUNNING_EXE:-}" | sed -n "s/^${unit}=//p")"
    case "${kind}" in
        other)   path="/usr/local/bin/zrok2"; sum="$(fake_digest "another zrok2")" ;;
        copy)    path="/usr/local/bin/zrok2"; sum="$(sha256sum "${bin}/zrok2" | cut -d' ' -f1)" ;;
        deleted) path="${bin}/zrok2 (deleted)"; sum="$(fake_digest "the replaced zrok2")" ;;
        differs) path="${bin}/zrok2"; sum="$(fake_digest "a zrok2 of other content")" ;;
        *)       path="${bin}/zrok2"; sum="$(sha256sum "${bin}/zrok2" | cut -d' ' -f1)" ;;
    esac
    if [[ "$1" == readlink ]]; then
        printf '%s\n' "${path}"
    else
        printf '%s  /proc/%s/exe\n' "${sum}" "$2"
    fi
}

# reads KEY=value lines from an env file without running it
fake_env_value() {
    local file="$1" key="$2"
    sed -n "s/^${key}=//p" "${file}" 2>/dev/null | tail -n 1
}

# an installation brings an instance's units, packages and data back: the stopped units, purged packages and removed
# paths a tear down recorded are forgotten
fake_installing() { rm -f "${FAKE_STATE}"/stopped-* "${FAKE_STATE}"/purged-* "${FAKE_STATE}/removed"; }

# fake_inventory: answers the controller inventory, the query read from standard input, as psql would print its rows.
# the session must open read-only and run the inventory, or it is refused. the counts are those of a run whose tests
# released everything: one canary account and its reserved name, and the bootstrap's frontend and namespace.
# FAKE_INVENTORY, comma-separated <kind>|<class>|<count>, replaces the count of a kind and class or adds one. FAKE_FAIL
# 'psql' fails the session as an unreachable database does, and 'psql-partial' leaves the shares and accesses out.
fake_inventory() {
    local sql first entry row i found
    local -a rows=("account|canary|1" "environment|temporary|0" "share|temporary|0" "access|temporary|0"
                   "frontend|bootstrap|1" "namespace|bootstrap|1" "name|canary-reserved|1")
    sql="$(cat)"
    first="${sql%%$'\n'*}"
    if [[ "${first}" == 'set default_transaction_read_only = on;' && "${sql}" == *"select 'scenario'"* \
            && "${sql}" != *"select 'inventory'"* ]]; then
        fake_scenario_query "${sql}"
        return
    fi
    if [[ "${first}" != 'set default_transaction_read_only = on;' || "${sql}" != *"select 'inventory'"* ]]; then
        echo "ERROR: fake psql: refusing a session that is not the read-only inventory" >&2
        printf 'psql session opening %s\n' "${first}" >> "${FAKE_STATE}/refused"
        return 3
    fi
    if fake_fails psql; then
        {
            echo 'psql: error: connection to server on socket "/var/run/postgresql/.s.PGSQL.5432" failed: No such file or directory'
            fake_command_line
        } >&2
        return 2
    fi
    IFS=',' read -ra entries <<< "${FAKE_INVENTORY:-}"
    for entry in "${entries[@]}"; do
        found=0
        for i in "${!rows[@]}"; do
            if [[ "${rows[i]%|*}" == "${entry%|*}" ]]; then
                rows[i]="${entry}"
                found=1
            fi
        done
        (( found )) || rows+=("${entry}")
    done
    for row in "${rows[@]}"; do
        if fake_fails psql-partial && [[ "${row}" == share\|* || "${row}" == access\|* ]]; then
            continue
        fi
        printf 'inventory|%s\n' "${row}"
    done
}

# ---- the scenarios' world ------------------------------------------------------
#
# what the end-to-end scenarios (dangerous.docker.test.bash --scenarios) act on, kept in $FAKE_STATE/world: the
# controller's accounts, environments, shares, accesses, reserved names and frontend mappings; the dynamic frontend's
# own map, its log and its AMQP subscription; the broker's scenario user; and the usage each share carried. the fake
# zrok2, curl and docker share it. the frontend learns a mapping change over AMQP only while it is subscribed, and
# otherwise from a full reconciliation, which runs whenever its log is read once its reconciliation interval is set.
#
#   FAKE_FAIL  private-corrupt (the access delivers other bytes), named-misrouted (a 'named' host serves another share),
#              share-not-released and access-not-released (stopped, they stay live on the controller), metrics-unrelated
#              (InfluxDB holds only another share's usage, and answers with it whatever the filter), metrics-misattributed
#              (the backend's usage is tagged with another environment), metrics-thin (a few bytes of usage),
#              frontend-config (the frontend configuration cannot be changed), broker-close-ignored (closing the
#              frontend's connection has no effect), amqp-leaks (mapping changes reach the frontend without a
#              subscription), no-reconnect (the frontend never resubscribes after the interruption), no-reconcile
#              (it never reconciles), reconcile-drops-only (its reconciliation drops, but adds and replaces nothing),
#              frontend-restarts (its process restarts when the subscription is restored)

FAKE_ZONE="zrok.127.0.0.1.sslip.io"
# a frontend token as controller.CreateToken makes them: 12 characters, mixed case
FAKE_FRONTEND_TOKEN="qR7xLm2KpZ9w"

fake_world() {
    W="${FAKE_STATE}/world"
    [[ -d "${W}" ]] && return 0
    mkdir -p "${W}"/{accounts,envs,shares,ctrl,fe,accesses,names,xfer}
    : > "${W}/frontend.log"
    printf 'guest' > "${W}/frontend-user"
    : > "${W}/subscribed"
}

# the frontend's log, as dl writes it to a container's output: one JSON object a line
fake_frontend_log() { printf '{"time":"2026-01-01T00:00:00Z","level":"INFO","msg":"%s"}\n' "$1" >> "${W}/frontend.log"; }

fake_home_key() { fake_digest "${HOME}" | cut -c1-16; }

# fake_publish <bind|unbind> <host> [<token>]: the controller's publication of a mapping change, which the frontend
# applies only while it is subscribed
fake_publish() {
    [[ -e "${W}/subscribed" ]] || fake_fails amqp-leaks || return 0
    if [[ "$1" == bind ]]; then
        printf '%s' "$3" > "${W}/fe/$2"
        fake_frontend_log "added mapping: '$2' -> '$3'"
    else
        rm -f "${W}/fe/$2"
        fake_frontend_log "removed mapping: '$2'"
    fi
}

# fake_frontend_tick: the frontend's subscriber, which reconnects whenever it is down, and is refused while its broker
# user has no permissions
fake_frontend_tick() {
    [[ -e "${W}/subscribed" ]] && return 0
    if [[ -e "${W}/permitted" ]] && ! { fake_fails no-reconnect && [[ -e "${W}/was-cleared" ]]; }; then
        : > "${W}/subscribed"
        fake_frontend_log "connected to amqp broker, consuming messages for frontend '${FAKE_FRONTEND_TOKEN}'"
    else
        fake_frontend_log "connecting to amqp broker at 'amqp://$(cat "${W}/frontend-user"):$(cat "${W}/broker-password" 2>/dev/null)@rabbitmq:5672'"
        fake_frontend_log "failed to connect to amqp broker: Exception (403) Reason: \\\"no access to this vhost\\\""
    fi
}

# fake_reconcile: the frontend's full reconciliation against the controller's mappings
fake_reconcile() {
    local f host total=0 added=0 replaced=0 dropped=0
    [[ -e "${W}/reconcile-interval" ]] && ! fake_fails no-reconcile || return 0
    for f in "${W}"/fe/*; do
        [[ -f "${f}" ]] || continue
        host="$(basename "${f}")"
        if [[ ! -f "${W}/ctrl/${host}" ]]; then
            fake_frontend_log "reconcile dropped mapping '${host}' ('$(cat "${f}")' -> none)"
            rm -f "${f}"
            dropped=$(( dropped + 1 ))
        fi
    done
    for f in "${W}"/ctrl/*; do
        [[ -f "${f}" ]] || continue
        total=$(( total + 1 ))
        host="$(basename "${f}")"
        fake_fails reconcile-drops-only && continue
        if [[ ! -f "${W}/fe/${host}" ]]; then
            cp "${f}" "${W}/fe/${host}"
            fake_frontend_log "reconcile added mapping '${host}' (none -> '$(cat "${f}")')"
            added=$(( added + 1 ))
        elif [[ "$(cat "${W}/fe/${host}")" != "$(cat "${f}")" ]]; then
            fake_frontend_log "reconcile replaced mapping '${host}' ('$(cat "${W}/fe/${host}")' id '1' -> '$(cat "${f}")' id '2')"
            cp "${f}" "${W}/fe/${host}"
            replaced=$(( replaced + 1 ))
        fi
    done
    fake_frontend_log "reconciled '${total}' mappings: '${added}' added, '${replaced}' replaced, '${dropped}' dropped in '1ms'"
}

# fake_frontend_restart: the frontend restarts as a new process, with the configuration it was given, and loads the
# controller's complete set of mappings
fake_frontend_restart() {
    local f n=0
    fake_next frontend-generation > /dev/null
    [[ -d "${FAKE_STATE}/world" ]] || return 0
    fake_world
    if [[ -f "${W}/configured-user" ]]; then
        cp "${W}/configured-user" "${W}/frontend-user"
        : > "${W}/reconcile-interval"
    fi
    rm -f "${W}/subscribed" "${W}"/fe/*
    for f in "${W}"/ctrl/*; do
        [[ -f "${f}" ]] || continue
        cp "${f}" "${W}/fe/$(basename "${f}")"
        n=$(( n + 1 ))
    done
    fake_frontend_log "retrieved '${n}' mappings in '1ms'"
    if [[ "$(cat "${W}/frontend-user")" == guest ]]; then
        : > "${W}/subscribed"
    else
        fake_frontend_tick
    fi
}

# fake_scenario_query <sql>: answers the scenarios' read-only queries, as psql prints their rows
fake_scenario_query() {
    local sql="$1" re f token email n
    fake_world
    re="s[.]token = '([a-z0-9]+)'"
    if [[ "${sql}" =~ ${re} ]]; then
        token="${BASH_REMATCH[1]}"
        if [[ -f "${W}/shares/${token}" ]]; then
            printf 'scenario|share|%s|%s|%s|%s\n' "${token}" "$(fake_field "${W}/shares/${token}" state)" \
                "$(fake_field "${W}/shares/${token}" env)" "$(fake_field "${W}/shares/${token}" acct)"
        fi
    fi
    re="m[.]name = '([a-z0-9.-]+)'"
    if [[ "${sql}" =~ ${re} && -f "${W}/ctrl/${BASH_REMATCH[1]}" ]]; then
        printf 'scenario|mapping|%s|%s\n' "${BASH_REMATCH[1]}" "$(cat "${W}/ctrl/${BASH_REMATCH[1]}")"
    fi
    re="a[.]email = '([^']+)'"
    if [[ "${sql}" =~ ${re} ]]; then
        email="${BASH_REMATCH[1]}"
        n=0
        for f in "${W}"/accesses/*; do
            [[ -f "${f}" && "$(fake_field "${f}" email)" == "${email}" ]] && n=$(( n + 1 ))
        done
        (( n == 0 )) || printf 'scenario|access|%s|%s\n' "${email}" "${n}"
    fi
    return 0
}

fake_field() { sed -n "s/^$2=//p" "$1"; }

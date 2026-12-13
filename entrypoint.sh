#!/bin/bash
# ContainerNetwork AutoFix (CNAF)
# Automatically recreates dependent containers when master container restarts
# https://github.com/buxxdev/containernetwork-autofix

# ============ ENVIRONMENT VARIABLES (with defaults) ============
MASTER_CONTAINER="${MASTER_CONTAINER:-GluetunVPN}"
RESTART_WAIT_TIME="${RESTART_WAIT_TIME:-15}"
LOG_FILE="${LOG_FILE:-/var/log/containernetwork-autofix.log}"
MAX_LOG_LINES="${MAX_LOG_LINES:-1000}"
MAX_RETRIES="${MAX_RETRIES:-10}"
RETRY_DELAY="${RETRY_DELAY:-10}"
RESTART_STOPPED_DEPENDENTS="${RESTART_STOPPED_DEPENDENTS:-false}"
# Compose containers are skipped by default: CNAF cannot recreate them and
# removing them loses them (issue #6). Set to false only if you relied on the
# old behaviour and your my-<name>.xml templates are accurate for them.
SKIP_COMPOSE_DEPENDENTS="${SKIP_COMPOSE_DEPENDENTS:-true}"
# Opt-in: recreate compose dependents with docker compose itself, from the
# compose files recorded in the container's labels. The compose files (and
# their project directory) must be mounted into CNAF at the same paths as on
# the host. A compose container is never recreated from a template on this
# path, whatever fails. Takes precedence over SKIP_COMPOSE_DEPENDENTS.
RECREATE_COMPOSE_DEPENDENTS="${RECREATE_COMPOSE_DEPENDENTS:-false}"
# Containers left pointing at a dead namespace are already without network, so
# repairing them when CNAF starts is safe. Set to false to only log them.
FIX_STALE_ON_START="${FIX_STALE_ON_START:-true}"
# When the master has a healthcheck, wait up to this many seconds for it to
# report healthy before recreating dependents. RESTART_WAIT_TIME is only used
# for a master without a healthcheck.
MASTER_HEALTH_TIMEOUT="${MASTER_HEALTH_TIMEOUT:-300}"
[[ "${MASTER_HEALTH_TIMEOUT}" =~ ^[0-9]+$ ]] || MASTER_HEALTH_TIMEOUT=300
[[ "${RESTART_WAIT_TIME}" =~ ^[0-9]+$ ]] || RESTART_WAIT_TIME=15
[[ "${MAX_RETRIES}" =~ ^[0-9]+$ ]] || MAX_RETRIES=10
[[ "${RETRY_DELAY}" =~ ^[0-9]+$ ]] || RETRY_DELAY=10
# ================================================================

# MASTER_CONTAINER may name several masters, separated by commas, for example
# "GluetunVPN,GluetunVPN-slskd". Each master is handled in its own pass, and
# during that pass MASTER_CONTAINER holds that master's name, so every function
# below works on one master at a time exactly as with a single master.
MASTERS=()
IFS=',' read -ra _master_list <<< "${MASTER_CONTAINER}"
for _m in "${_master_list[@]}"; do
    _m="${_m#"${_m%%[![:space:]]*}"}"
    _m="${_m%"${_m##*[![:space:]]}"}"
    [ -z "${_m}" ] && continue
    case " ${MASTERS[*]} " in *" ${_m} "*) continue ;; esac
    MASTERS+=("${_m}")
done
unset _m _master_list
[ ${#MASTERS[@]} -eq 0 ] && MASTERS=(GluetunVPN)
MASTER_CONTAINER="${MASTERS[0]}"
# The current id of each master, by name.
declare -A MASTER_ID

# is_master reports whether a container name is one of the configured masters.
is_master() {
    local m
    for m in "${MASTERS[@]}"; do
        [ "$1" = "${m}" ] && return 0
    done
    return 1
}

log_message() {
    echo "$(date '+%Y-%m-%d %H:%M:%S'): $1" | tee -a ${LOG_FILE}
}

rotate_log() {
    if [ -f "${LOG_FILE}" ]; then
        local lines=$(wc -l < "${LOG_FILE}" 2>/dev/null || echo 0)
        if [ $lines -gt ${MAX_LOG_LINES} ]; then
            tail -n ${MAX_LOG_LINES} "${LOG_FILE}" > "${LOG_FILE}.tmp"
            mv "${LOG_FILE}.tmp" "${LOG_FILE}"
        fi
    fi
}

# is_compose_container reports whether a container was created by docker
# compose. Compose records the project name in a label, and compose owns the
# container's definition: there is no dockerMan template for it, so CNAF must
# not remove it. Before this check, such a container was stopped, removed and
# then lost, because recreation reads /templates/my-<name>.xml which does not
# exist for it. Reported as issue #6.
is_compose_container() {
    local project
    project=$(docker inspect "$1" --format '{{index .Config.Labels "com.docker.compose.project"}}' 2>/dev/null)
    [ -n "${project}" ] && [ "${project}" != "<no value>" ]
}

# compose_project_of prints the compose project and service for the log line,
# so the user can see exactly which stack to bring up again.
compose_project_of() {
    local project service
    project=$(docker inspect "$1" --format '{{index .Config.Labels "com.docker.compose.project"}}' 2>/dev/null)
    service=$(docker inspect "$1" --format '{{index .Config.Labels "com.docker.compose.service"}}' 2>/dev/null)
    [ "${service}" = "<no value>" ] && service="?"
    echo "${project}/${service}"
}

# compose_label prints one com.docker.compose.* label of a container, or
# nothing. docker inspect prints the literal string "<no value>" for a label
# that is not set, which must never reach a command line.
compose_label() {
    local value
    value=$(docker inspect "$1" --format "{{index .Config.Labels \"com.docker.compose.$2\"}}" 2>/dev/null)
    [ "${value}" = "<no value>" ] && value=""
    printf '%s' "${value}"
}

# valid_compose_name accepts the characters compose allows in project and
# service names. Label values are passed to docker compose as arguments, so
# anything else (empty, whitespace, a leading dash that would read as an
# option) is rejected rather than passed through.
valid_compose_name() {
    [[ "$1" =~ ^[A-Za-z0-9][A-Za-z0-9_.-]*$ ]]
}

# recreate_compose_dependent recreates a compose dependent with docker compose,
# using the project, service, working directory and config files compose
# recorded in the container's labels. It does not stop or remove the container
# first: compose replaces it only once it has everything it needs, so every
# early failure leaves the container exactly as it was. It never falls back to
# a dockerMan template. Returns 0 only when the container is verified running
# (or stopped on purpose) and attached to the current master.
recreate_compose_dependent() {
    local CONTAINER=$1 NEW_MASTER_ID=$2 WAS_RUNNING=$3
    local PROJECT SERVICE WORKDIR FILES f found=0 rc status
    local ARGS=()

    PROJECT=$(compose_label "${CONTAINER}" project)
    SERVICE=$(compose_label "${CONTAINER}" service)
    WORKDIR=$(compose_label "${CONTAINER}" project.working_dir)
    FILES=$(compose_label "${CONTAINER}" project.config_files)

    if ! valid_compose_name "${PROJECT}" || ! valid_compose_name "${SERVICE}"; then
        log_message "✗ ERROR: ${CONTAINER} has an unusable compose project/service label ('${PROJECT}'/'${SERVICE}'), left untouched"
        return 1
    fi
    log_message "${CONTAINER} is managed by docker compose (project ${PROJECT}, service ${SERVICE}), recreating it with compose"

    if ! docker compose version >/dev/null 2>&1; then
        log_message "✗ ERROR: docker compose is not available inside CNAF, ${CONTAINER} left untouched"
        return 1
    fi

    ARGS=(-p "${PROJECT}")
    if [ -n "${WORKDIR}" ]; then
        if [ -d "${WORKDIR}" ]; then
            ARGS+=(--project-directory "${WORKDIR}")
        else
            log_message "  project directory ${WORKDIR} is not mounted into CNAF, relying on the compose files' own location"
        fi
    fi

    local IFS_SAVE=$IFS FLIST=()
    IFS=',' read -ra FLIST <<< "${FILES}"
    IFS=$IFS_SAVE
    for f in "${FLIST[@]}"; do
        [ -z "${f}" ] && continue
        if [ -f "${f}" ]; then
            ARGS+=(-f "${f}")
            found=1
        else
            log_message "  compose file ${f} is not mounted into CNAF, skipped"
        fi
    done
    if [ "${found}" -eq 0 ]; then
        log_message "✗ ERROR: none of the compose files of ${CONTAINER} are mounted into CNAF (${FILES:-no config_files label}), left untouched"
        log_message "  Mount them read-only at the same path as on the host, e.g. -v /path/to/project:/path/to/project:ro"
        return 1
    fi

    log_message "Executing: docker compose ${ARGS[*]} up -d --no-deps --force-recreate ${SERVICE}"
    docker compose "${ARGS[@]}" up -d --no-deps --force-recreate "${SERVICE}" 2>&1 </dev/null \
        | while IFS= read -r line; do log_message "  compose: ${line}"; done
    rc=${PIPESTATUS[0]}
    if [ "${rc}" -ne 0 ]; then
        log_message "✗ ERROR: docker compose exited with ${rc} for ${CONTAINER}"
    fi

    # Verify whatever compose did, success or not: the container must exist,
    # be attached to the current master and be running.
    if ! verify_dependent "${CONTAINER}" "${NEW_MASTER_ID:0:12}"; then
        log_message "✗ ERROR: ${CONTAINER} is not attached to the current ${MASTER_CONTAINER} after compose"
        return 1
    fi
    status=$(docker inspect "${CONTAINER}" --format "{{.State.Status}}" 2>/dev/null)
    if [ "${status}" != "running" ]; then
        log_message "✗ ERROR: ${CONTAINER} was recreated by compose but is ${status:-missing}, not running"
        return 1
    fi

    if [ "${WAS_RUNNING}" = false ]; then
        docker stop "${CONTAINER}" >/dev/null 2>&1
        log_message "${CONTAINER} stopped (preserving original state)"
    fi
    log_message "✓ ${CONTAINER} recreated with docker compose"
    return 0
}

# verify_dependent checks the result of a recreate instead of trusting the
# exit code. Two things go wrong in practice and both used to be invisible:
# the container can come back attached to the old namespace, and Unraid
# recreates dependents itself, so ours can collide with a container that is
# already correct. Returns 0 when the container is attached to the expected
# master.
verify_dependent() {
    local container=$1 expected_master=$2
    local mode status
    mode=$(docker inspect "${container}" --format "{{.HostConfig.NetworkMode}}" 2>/dev/null)
    status=$(docker inspect "${container}" --format "{{.State.Status}}" 2>/dev/null)
    if [ -z "${status}" ]; then
        log_message "  verify: ${container} does not exist"
        return 1
    fi
    # Docker normally normalises --net=container:<name> to the master's id,
    # which is what CNAF matches on everywhere. Accept the name form too, so a
    # setup where it is not normalised is not reported as a failure.
    case "${mode}" in
        container:${expected_master}*|container:${MASTER_CONTAINER})
            log_message "  verify: ${container} is ${status} and attached to the current ${MASTER_CONTAINER}"
            return 0
            ;;
        container:*)
            log_message "  verify: ${container} is ${status} but still attached to ${mode}, not the current ${MASTER_CONTAINER}"
            return 1
            ;;
        *)
            log_message "  verify: ${container} is ${status} with network mode ${mode:-unknown}"
            return 1
            ;;
    esac
}

get_container_id() {
    docker inspect $1 --format "{{.Id}}" 2>/dev/null
}

# ts_key turns a docker timestamp into text that sorts in time order. Docker
# prints UTC with the fraction's trailing zeros trimmed (".1Z", ".12Z"), which
# does not compare correctly as text until the fraction is padded.
ts_key() {
    local t=${1%Z} s f=0
    s=${t%%.*}
    [ "${s}" != "${t}" ] && f=${t#*.}
    f="${f}000000000"
    printf '%s.%s' "${s}" "${f:0:9}"
}

# master_health prints the master's health status, or nothing when it has no
# healthcheck (or does not exist at this moment).
master_health() {
    docker inspect "${MASTER_CONTAINER}" --format '{{if .State.Health}}{{.State.Health.Status}}{{end}}' 2>/dev/null
}

# joined_current_namespace reports whether a dependent is already running in
# the master's current network namespace: attached to the current master and
# started after the master's current start. The id alone does not tell: a plain
# restart keeps the master's id but gives it a new namespace, and a dependent
# started before that is cut off even though its id matches. Used to leave
# alone what Unraid, compose or an earlier pass has already recreated.
joined_current_namespace() {
    local container=$1 master_id=$2
    local mode status dep_started master_started
    read -r mode status dep_started < <(docker inspect "${container}" \
        --format '{{.HostConfig.NetworkMode}} {{.State.Status}} {{.State.StartedAt}}' 2>/dev/null)
    [ "${status}" = "running" ] || return 1
    case "${mode}" in
        container:${master_id:0:12}*|container:${MASTER_CONTAINER}) ;;
        *) return 1 ;;
    esac
    master_started=$(docker inspect "${MASTER_CONTAINER}" --format '{{.State.StartedAt}}' 2>/dev/null)
    [ -n "${master_started}" ] && [ -n "${dep_started}" ] || return 1
    [[ "$(ts_key "${dep_started}")" > "$(ts_key "${master_started}")" ]]
}

# wait_for_master waits until the master is ready for its dependents. With a
# healthcheck that means healthy, up to MASTER_HEALTH_TIMEOUT seconds. The old
# fixed RESTART_WAIT_TIME was a guess: too short for a slow VPN handshake, and
# it let CNAF start removing dependents while Unraid was still recreating them
# itself. A master without a healthcheck still gets the fixed wait.
wait_for_master() {
    local health waited=0
    health=$(master_health)
    if [ -z "${health}" ] && docker inspect "${MASTER_CONTAINER}" >/dev/null 2>&1; then
        log_message "${MASTER_CONTAINER} has no healthcheck, waiting ${RESTART_WAIT_TIME} seconds for it to settle..."
        sleep "${RESTART_WAIT_TIME}"
        return 0
    fi
    log_message "Waiting up to ${MASTER_HEALTH_TIMEOUT} seconds for ${MASTER_CONTAINER} to report healthy..."
    while [ "${waited}" -lt "${MASTER_HEALTH_TIMEOUT}" ]; do
        if [ "${health}" = "healthy" ]; then
            log_message "✓ ${MASTER_CONTAINER} is healthy (after ${waited} seconds)"
            return 0
        fi
        sleep 5
        waited=$((waited + 5))
        health=$(master_health)
    done
    log_message "⚠ ${MASTER_CONTAINER} is ${health:-not running} after ${MASTER_HEALTH_TIMEOUT} seconds, going ahead so its dependents are at least attached to it"
}

# template_targets_master reports whether a container's Unraid template says
# it belongs to our master container. This is the evidence used before
# touching a container whose network namespace target no longer exists: the
# stored network mode only tells us which id it had, not whose it was.
template_targets_master() {
    local template="/templates/my-${1}.xml" master="${2:-${MASTER_CONTAINER}}"
    [ -f "${template}" ] || return 1
    local extra network word
    extra=$(xml_get "${template}" "/Container/ExtraParams")
    network=$(xml_get "${template}" "/Container/Network")
    # The name has to match whole: a plain substring match took a second
    # master such as "GluetunVPN-slskd" for "GluetunVPN" and recreated its
    # dependents as if they were ours. Covers <Network>container:X</Network>,
    # --net=container:X, --network=container:X and --net container:X, with or
    # without quotes.
    for word in ${network} ${extra}; do
        word=${word//\'/}
        word=${word//\"/}
        word=${word#--net=}
        word=${word#--network=}
        [ "${word}" = "container:${master}" ] && return 0
    done
    return 1
}

# template_targets_other_master reports whether a container's template names
# one of the other configured masters. Its pass handles that container, so the
# current pass passes it by without a log line.
template_targets_other_master() {
    local m
    for m in "${MASTERS[@]}"; do
        [ "${m}" = "${MASTER_CONTAINER}" ] && continue
        template_targets_master "$1" "${m}" && return 0
    done
    return 1
}

# get_stale_dependents finds containers whose network namespace points at a
# container that no longer exists. Those have no network at all, and CNAF used
# to be blind to them: get_dependent_containers only matches the *current*
# master id, so a container that missed one cycle (CNAF was down, the container
# was stopped, a pass was skipped) stayed broken for ever.
#
# Deliberately conservative. A container is only reported when its namespace
# target is gone AND its template names our master, so containers that share
# another container's namespace are never touched.
get_stale_dependents() {
    local master_id=$1 previous_id=$2
    local stale=()

    for container in $(docker ps -a --format "{{.Names}}"); do
        # Our own backups from a recreate in progress or a failed one.
        case "${container}" in *-cnaf-old) continue ;; esac
        is_master "$container" && continue
        local network_mode target
        network_mode=$(docker inspect $container --format "{{.HostConfig.NetworkMode}}" 2>/dev/null)
        case "${network_mode}" in container:*) ;; *) continue ;; esac
        target=${network_mode#container:}

        # Already on the current master, or stored by name, which verify
        # treats as correct.
        [[ "${master_id}" == ${target}* ]] && continue
        [ "${target}" = "${MASTER_CONTAINER}" ] && continue
        # On the master's previous id: the caller already has it as a
        # dependent, so it is neither somebody else's nor worth a log line.
        [ -n "${previous_id}" ] && [[ "${previous_id}" == ${target}* ]] && continue

        # The namespace target still exists, so this is somebody else's
        # pairing. Leave it alone.
        docker inspect "${target}" >/dev/null 2>&1 && continue

        if template_targets_master "${container}"; then
            stale+=("$container")
        elif template_targets_other_master "${container}"; then
            continue
        else
            # Note: this function's stdout is captured by the caller, so the
            # log line has to go to stderr or it ends up in the returned list.
            log_message "  ${container} points at a container that is gone, but its template does not name ${MASTER_CONTAINER}, so CNAF leaves it alone" >&2
        fi
    done

    echo "${stale[@]}"
}

get_dependent_containers() {
    local master_id=$1
    local dependents=()
    # An empty id would match every container:* network mode, including
    # containers that share some other container's namespace.
    [ -n "${master_id}" ] || return 0
    
    for container in $(docker ps -a --format "{{.Names}}"); do
        # Our own backups from a recreate in progress or a failed one.
        case "${container}" in *-cnaf-old) continue ;; esac
        if ! is_master "$container"; then
            network_mode=$(docker inspect $container --format "{{.HostConfig.NetworkMode}}" 2>/dev/null)
            if [[ $network_mode == container:$master_id* ]]; then
                dependents+=("$container")
            fi
        fi
    done
    
    echo "${dependents[@]}"
}

# start_was_blocked reports whether the last attempt to start a container
# failed because its master was not running. Something did try to start it, so
# it is meant to run. Docker clears the error on the next successful start.
start_was_blocked() {
    local status error
    read -r status error < <(docker inspect "$1" \
        --format '{{.State.Status}} {{.State.Error}}' 2>/dev/null)
    case "${status}" in created|exited) ;; *) return 1 ;; esac
    [[ "${error}" == *"cannot join network"*"non running container"* ]]
}

# get_unjoined_dependents lists containers that point at the master's new id
# but are not in its network. Unraid rebuilds the dependents itself when it
# updates the master. If the master was not running at that moment they are
# created on the right id and never started, and if the master started once
# more afterwards they run in a network that is gone. Looking only for the
# old id misses both.
get_unjoined_dependents() {
    local master_id=$1 container status
    local unjoined=()
    for container in $(get_dependent_containers "${master_id}"); do
        joined_current_namespace "${container}" "${master_id}" && continue
        status=$(docker inspect "${container}" --format '{{.State.Status}}' 2>/dev/null)
        case "${status}" in
            running) ;;
            created|exited)
                if [ "${RESTART_STOPPED_DEPENDENTS}" != "true" ] && ! start_was_blocked "${container}"; then
                    # To stderr: stdout is the returned list.
                    log_message "  ${container} is ${status} on the current ${MASTER_CONTAINER}, left stopped (RESTART_STOPPED_DEPENDENTS=false)" >&2
                    continue
                fi
                ;;
            *) continue ;;
        esac
        unjoined+=("${container}")
    done
    echo "${unjoined[@]}"
}

# start_on_current_master starts a stopped dependent that already points at
# the master's current id. Docker joins the network at start, so there is
# nothing to recreate. Returns 1 when it does not apply or did not work.
start_on_current_master() {
    local container=$1 master_id=$2 status mode output
    read -r status mode < <(docker inspect "${container}" \
        --format '{{.State.Status}} {{.HostConfig.NetworkMode}}' 2>/dev/null)
    case "${status}" in created|exited) ;; *) return 1 ;; esac
    [[ "${mode}" == "container:${master_id}"* ]] || return 1
    if start_was_blocked "${container}"; then
        log_message "${container} could not start earlier because ${MASTER_CONTAINER} was not running, starting it now"
    elif [ "${RESTART_STOPPED_DEPENDENTS}" = "true" ]; then
        log_message "${container} was ${status} on the current ${MASTER_CONTAINER}, starting it (RESTART_STOPPED_DEPENDENTS=true)"
    else
        return 1
    fi
    if ! output=$(docker start "${container}" 2>&1); then
        log_message "  docker start ${container} failed: ${output}"
        return 1
    fi
    if ! joined_current_namespace "${container}" "${master_id}"; then
        log_message "  ${container} did not stay running"
        return 1
    fi
    log_message "✓ ${container} started on the current ${MASTER_CONTAINER}"
}

# xml_get: extract text content from a template using xpath, with double
# entity decoding to match how Unraid Apply handles its templates.
# Unraid templates routinely contain double-encoded entities like "&amp;gt;"
# (8 chars representing the literal "&gt;") in fields like ExtraParams.
# Unraid's Apply button decodes these all the way to ">" before passing to
# docker run, which requires two passes:
#   pass 1 (xmlstarlet -T): "&amp;gt;" -> "&gt;"
#   pass 2 (sed):           "&gt;"     -> ">"
# The original sed-based parser did zero decoding, leaving literal "&amp;gt;"
# in --health-cmd strings and breaking healthchecks on every recreated container.
xml_get() {
    local template="$1"
    local xpath="$2"
    xmlstarlet sel -T -t -v "${xpath}" "${template}" 2>/dev/null \
        | sed -e 's/&lt;/</g' \
              -e 's/&gt;/>/g' \
              -e 's/&quot;/"/g' \
              -e "s/&apos;/'/g" \
              -e 's/&amp;/\&/g'
}

recreate_container_from_template() {
    local CONTAINER=$1
    local TEMPLATE="/templates/my-${CONTAINER}.xml"

    if [ ! -f "${TEMPLATE}" ]; then
        log_message "✗ ERROR: Template not found: ${TEMPLATE}"
        return 1
    fi

    log_message "Parsing template for ${CONTAINER}..."

    # Extract container metadata using xmlstarlet (handles XML entity decoding)
    local REPOSITORY=$(xml_get "${TEMPLATE}" "/Container/Repository")
    local NETWORK=$(xml_get "${TEMPLATE}" "/Container/Network")
    local PRIVILEGED=$(xml_get "${TEMPLATE}" "/Container/Privileged")
    local EXTRA_PARAMS=$(xml_get "${TEMPLATE}" "/Container/ExtraParams")
    local POST_ARGS=$(xml_get "${TEMPLATE}" "/Container/PostArgs")
    local ICON=$(xml_get "${TEMPLATE}" "/Container/Icon")
    local WEBUI=$(xml_get "${TEMPLATE}" "/Container/WebUI")
    local SHELL_VAL=$(xml_get "${TEMPLATE}" "/Container/Shell")
    local SUPPORT=$(xml_get "${TEMPLATE}" "/Container/Support")
    local PROJECT=$(xml_get "${TEMPLATE}" "/Container/Project")

    if [ -z "$REPOSITORY" ]; then
        log_message "✗ ERROR: Could not parse Repository from template"
        return 1
    fi

    log_message "Repository: ${REPOSITORY}"
    log_message "Network: ${NETWORK}"

    # Build docker run command
    local DOCKER_CMD="docker run -d --name='${CONTAINER}'"

    # Add Unraid management labels (makes container manageable in Unraid GUI)
    # Upstream only emits icon + managed; we add webui/shell/support/project
    # so right-click WebUI/console menus keep working after rebuild (Bug B fix).
    DOCKER_CMD="${DOCKER_CMD} -l net.unraid.docker.managed=dockerman"
    if [ -n "$ICON" ]; then
        DOCKER_CMD="${DOCKER_CMD} -l net.unraid.docker.icon='${ICON}'"
    fi
    if [ -n "$WEBUI" ]; then
        DOCKER_CMD="${DOCKER_CMD} -l net.unraid.docker.webui='${WEBUI}'"
    fi
    if [ -n "$SHELL_VAL" ]; then
        DOCKER_CMD="${DOCKER_CMD} -l net.unraid.docker.shell='${SHELL_VAL}'"
    fi
    if [ -n "$SUPPORT" ]; then
        DOCKER_CMD="${DOCKER_CMD} -l net.unraid.docker.support='${SUPPORT}'"
    fi
    if [ -n "$PROJECT" ]; then
        DOCKER_CMD="${DOCKER_CMD} -l net.unraid.docker.project='${PROJECT}'"
    fi

    # Add network — but skip if EXTRA_PARAMS already specifies one.
    #
    # Unraid templates that route a container through a VPN container
    # commonly carry both `<Network>none</Network>` AND a `--net=container:X`
    # entry in ExtraParams. Unraid's own Apply button intelligently uses
    # only the ExtraParams value; CNAF used to emit both, producing a
    # docker run with two `--net=` flags.
    #
    # On Docker ≤ 23 this was a silent "last wins" — broken-looking but
    # functional. On Docker 24+ (which ships with current Unraid releases)
    # the daemon validates and returns exit code 125 even though the
    # container ID has already been allocated. The container ends up in
    # a broken Created state with both network modes pinned, and Unraid
    # cannot start it from the GUI ("No such container" via dockerMan).
    #
    # Detection regex matches `--net=`, `--net `, `--network=`, and
    # `--network ` either at the start of EXTRA_PARAMS or following
    # whitespace, so it doesn't false-positive on tokens like `--net-alias`.
    if [ -n "$NETWORK" ]; then
        if echo "$EXTRA_PARAMS" | grep -qE '(^|[[:space:]])--net(work)?(=|[[:space:]])'; then
            log_message "Network field present but ExtraParams contains --net/--network — using ExtraParams value (avoids duplicate --net flag)"
        else
            DOCKER_CMD="${DOCKER_CMD} --net='${NETWORK}'"
        fi
    fi

    # Add privileged
    if [ "$PRIVILEGED" = "true" ]; then
        DOCKER_CMD="${DOCKER_CMD} --privileged"
    fi

    # Parse <Config> entries via xmlstarlet xpath iteration. This replaces
    # the upstream grep+sed line-tracking approach which had no Device case
    # (Bug C fix). Logic for Path/Variable/Port/Label is identical to upstream.
    #
    # NOTE: This count() call deliberately does NOT use xml_get / the sed
    # decoding pipeline. count() returns a number, not a string — entity
    # decoding would be a no-op at best and a parse error at worst.
    local config_count=$(xmlstarlet sel -t -v "count(/Container/Config)" "${TEMPLATE}" 2>/dev/null)
    [ -z "$config_count" ] && config_count=0

    local i=1
    while [ "$i" -le "$config_count" ]; do
        local config_type=$(xml_get "${TEMPLATE}" "/Container/Config[${i}]/@Type")
        local target=$(xml_get "${TEMPLATE}" "/Container/Config[${i}]/@Target")
        local mode=$(xml_get "${TEMPLATE}" "/Container/Config[${i}]/@Mode")
        local value=$(xml_get "${TEMPLATE}" "/Container/Config[${i}]")

        i=$((i + 1))

        # Skip if no value or target (matches upstream behavior)
        [ -z "$value" ] && continue

        case "$config_type" in
            "Path")
                [ -z "$target" ] && continue
                if [ -n "$mode" ] && [ "$mode" != "{3}" ]; then
                    DOCKER_CMD="${DOCKER_CMD} -v '${value}':'${target}':'${mode}'"
                else
                    DOCKER_CMD="${DOCKER_CMD} -v '${value}':'${target}':'rw'"
                fi
                ;;
            "Variable")
                [ -z "$target" ] && continue
                DOCKER_CMD="${DOCKER_CMD} -e '${target}'='${value}'"
                ;;
            "Port")
                [ -z "$target" ] && continue
                # Skip port mappings when using container network mode
                if [[ ! "$NETWORK" =~ ^container: ]]; then
                    if [ -n "$mode" ] && [ "$mode" != "{3}" ]; then
                        DOCKER_CMD="${DOCKER_CMD} -p ${value}:${target}/${mode}"
                    else
                        DOCKER_CMD="${DOCKER_CMD} -p ${value}:${target}"
                    fi
                fi
                ;;
            "Label")
                [ -z "$target" ] && continue
                DOCKER_CMD="${DOCKER_CMD} -l '${target}'='${value}'"
                ;;
            "Device")
                # Hardware passthrough: GPU (/dev/dri), DVB tuners, USB.
                # Bug C fix — upstream had no Device case.
                DOCKER_CMD="${DOCKER_CMD} --device='${value}'"
                ;;
        esac
    done
    
    # Add extra params
    if [ -n "$EXTRA_PARAMS" ]; then
        DOCKER_CMD="${DOCKER_CMD} ${EXTRA_PARAMS}"
    fi
    
    # Add repository
    DOCKER_CMD="${DOCKER_CMD} '${REPOSITORY}'"
    
    # Add post args
    if [ -n "$POST_ARGS" ]; then
        DOCKER_CMD="${DOCKER_CMD} ${POST_ARGS}"
    fi
    
    # Mask env-var values in the log line. The executed DOCKER_CMD is
    # unchanged; only the log string is sanitized. Keeps passwords,
    # API keys, and tokens out of the log file even if the file is
    # shared or backed up.
    SAFE_CMD=$(echo "${DOCKER_CMD}" | sed -E "s/(-e '[^']+')='[^']*'/\1='***'/g")
    log_message "Docker command: ${SAFE_CMD}"
    log_message "Executing docker run..."
    
    # Execute the command. Docker's error goes into the log, which used to
    # say only "Failed to recreate" with the reason lost on the console.
    local RUN_OUTPUT RUN_RC
    RUN_OUTPUT=$(eval ${DOCKER_CMD} 2>&1 </dev/null)
    RUN_RC=$?
    if [ ${RUN_RC} -ne 0 ]; then
        log_message "  docker run failed: $(printf '%s' "${RUN_OUTPUT}" | tail -n 3)"
    fi
    return ${RUN_RC}
}

# process_dependent recreates one dependent container and reports what
# actually happened. Extracted so both the master-restart trigger and the
# startup check for stranded containers use exactly the same path.
process_dependent() {
    local CONTAINER=$1 NEW_MASTER_ID=$2
    local CONTAINER_STATE WAS_RUNNING RM_OUTPUT STOP_OUTPUT

    log_message "Processing ${CONTAINER}..."

    # Checked again right before acting, because the list was made before
    # the wait: Unraid recreates dependents on its own when it updates the
    # master, and removing one it has just recreated only causes churn and
    # name conflicts.
    if joined_current_namespace "${CONTAINER}" "${NEW_MASTER_ID}"; then
        log_message "⊘ ${CONTAINER} is already running on the current ${MASTER_CONTAINER}, left as is"
        return 0
    fi

    # Opt-in compose path. Handled completely here: whatever happens, a
    # compose container never continues to the stop/remove/template path.
    if [ "${RECREATE_COMPOSE_DEPENDENTS}" = "true" ] && is_compose_container ${CONTAINER}; then
        local compose_was_running=false
        CONTAINER_STATE=$(docker inspect ${CONTAINER} --format "{{.State.Status}}" 2>/dev/null)
        if [ "$CONTAINER_STATE" == "running" ] || [ "$RESTART_STOPPED_DEPENDENTS" = "true" ] \
            || start_was_blocked ${CONTAINER}; then
            compose_was_running=true
        fi
        recreate_compose_dependent ${CONTAINER} ${NEW_MASTER_ID} ${compose_was_running}
        return 0
    fi

    # Never remove what cannot be recreated. A compose container has
    # no template, and recreating it from a stale one left over from
    # before it moved to compose gives it the wrong configuration.
    # Leave it to compose and say so.
    if [ "${SKIP_COMPOSE_DEPENDENTS}" = "true" ] && is_compose_container ${CONTAINER}; then
        log_message "⊘ ${CONTAINER} is managed by docker compose ($(compose_project_of ${CONTAINER})), left untouched"
        log_message "  CNAF cannot recreate compose containers. Run 'docker compose up -d' for that project, or set network_mode: service:${MASTER_CONTAINER} with depends_on so compose reattaches it itself."
        return 0
    fi

    # Already on the right id, only not running: start it. Needs no template.
    # If that fails, go on and recreate it.
    start_on_current_master "${CONTAINER}" "${NEW_MASTER_ID}" && return 0

    # Never remove what cannot be recreated, part two. Recreation reads the
    # container's Unraid template, and the check used to come after the
    # container was already stopped and removed, so a dependent without one
    # (started with docker run, or CNAF used outside Unraid) was lost.
    if [ ! -f "/templates/my-${CONTAINER}.xml" ]; then
        log_message "⊘ ${CONTAINER} has no Unraid template (my-${CONTAINER}.xml), so CNAF cannot recreate it and leaves it untouched"
        log_message "  Recreate it yourself so it joins the current ${MASTER_CONTAINER}."
        return 0
    fi

    CONTAINER_STATE=$(docker inspect ${CONTAINER} --format "{{.State.Status}}" 2>/dev/null)
    WAS_RUNNING=false
    if [ "$CONTAINER_STATE" == "running" ]; then
        WAS_RUNNING=true
        log_message "${CONTAINER} was running, will restart after rebuild"
    elif [ "$RESTART_STOPPED_DEPENDENTS" = "true" ]; then
        # Opt-in: pick up dependents that were stopped at trigger time
        # and start them after the rebuild. Only fires during the
        # master-container restart trigger, not as a continuous
        # healthcheck loop.
        WAS_RUNNING=true
        log_message "${CONTAINER} was ${CONTAINER_STATE}, will start after rebuild (RESTART_STOPPED_DEPENDENTS=true)"
    elif start_was_blocked "${CONTAINER}"; then
        WAS_RUNNING=true
        log_message "${CONTAINER} could not start earlier because ${MASTER_CONTAINER} was not running, will start after rebuild"
    else
        log_message "${CONTAINER} was ${CONTAINER_STATE}, will remain stopped after rebuild"
    fi

    STOP_OUTPUT=$(docker stop ${CONTAINER} 2>&1) \
        || log_message "  docker stop ${CONTAINER} failed: ${STOP_OUTPUT}"
    if [ "$(docker inspect ${CONTAINER} --format '{{.State.Status}}' 2>/dev/null)" = "running" ]; then
        # Going on would start a second copy next to it.
        log_message "✗ ERROR: ${CONTAINER} is still running after docker stop, left untouched"
        return 0
    fi
    # Keep the old container until the new one exists. It used to be
    # removed first, so a failed docker run (image not pullable while the
    # network is down, a broken template) left no container at all. Now it
    # is renamed out of the way, deleted only after a successful recreate,
    # and renamed back if the recreate fails.
    local BACKUP="${CONTAINER}-cnaf-old" RENAME_OUTPUT
    if docker inspect "${BACKUP}" >/dev/null 2>&1; then
        log_message "✗ ERROR: ${BACKUP} already exists from an earlier failed attempt, so ${CONTAINER} is left untouched. Check both and remove the one you do not need."
        return 0
    fi
    local RENAMED=false
    RENAME_OUTPUT=$(docker rename ${CONTAINER} ${BACKUP} 2>&1) && RENAMED=true
    if docker inspect ${CONTAINER} >/dev/null 2>&1; then
        # The name is still taken: the rename failed, or something else
        # recreated the container in the meantime.
        if verify_dependent ${CONTAINER} ${NEW_MASTER_ID:0:12}; then
            log_message "⊘ ${CONTAINER} is already on the current ${MASTER_CONTAINER}, left as is"
            # If our rename did go through, the old container is now
            # redundant.
            docker rm "${BACKUP}" >/dev/null 2>&1
        elif docker inspect "${BACKUP}" >/dev/null 2>&1; then
            log_message "✗ ERROR: ${CONTAINER} was recreated by something else but is not on the current ${MASTER_CONTAINER}; the previous one is kept as ${BACKUP}"
        else
            log_message "✗ ERROR: could not rename ${CONTAINER} out of the way: ${RENAME_OUTPUT}"
        fi
        return 0
    fi

    if recreate_container_from_template ${CONTAINER}; then
        if verify_dependent ${CONTAINER} ${NEW_MASTER_ID:0:12}; then
            log_message "✓ ${CONTAINER} recreated successfully!"
        else
            log_message "✗ ERROR: ${CONTAINER} was recreated but is not on the current ${MASTER_CONTAINER}"
        fi
        if [ "${RENAMED}" = true ]; then
            RM_OUTPUT=$(docker rm "${BACKUP}" 2>&1) \
                || log_message "  could not remove the old container ${BACKUP}: ${RM_OUTPUT}"
        fi

        if [ "$WAS_RUNNING" = false ]; then
            docker stop ${CONTAINER} >/dev/null 2>&1
            log_message "${CONTAINER} stopped (preserving original state)"
        fi
        return 0
    fi

    # The recreate failed. A *running* container under the name means
    # something else, usually Unraid's own dependent rebuild, created it
    # first. One that is not running is most likely our own: docker run
    # creates the container before starting it, and leaves it behind when
    # the start fails (a master that is down again, a missing device).
    # Remove that one (never with -f) so the previous container can go back.
    if [ "$(docker inspect ${CONTAINER} --format '{{.State.Status}}' 2>/dev/null)" != "running" ] \
        && docker inspect ${CONTAINER} >/dev/null 2>&1; then
        RM_OUTPUT=$(docker rm ${CONTAINER} 2>&1) \
            || log_message "  could not remove the failed new ${CONTAINER}: ${RM_OUTPUT}"
    fi
    if [ "$(docker inspect ${CONTAINER} --format '{{.State.Status}}' 2>/dev/null)" = "running" ] \
        && verify_dependent ${CONTAINER} ${NEW_MASTER_ID:0:12}; then
        log_message "⊘ ${CONTAINER} was already recreated by something else, left as is"
        docker rm "${BACKUP}" >/dev/null 2>&1
        return 0
    fi
    if docker inspect ${CONTAINER} >/dev/null 2>&1; then
        log_message "✗ ERROR: Failed to recreate ${CONTAINER}. The container now called ${CONTAINER} is not on the current ${MASTER_CONTAINER}; the previous one is kept as ${BACKUP}. Remove whichever you do not need."
        return 0
    fi
    if docker rename "${BACKUP}" ${CONTAINER} >/dev/null 2>&1; then
        log_message "✗ ERROR: Failed to recreate ${CONTAINER}. The previous container is back in place"
        if [ "$WAS_RUNNING" = true ]; then
            local START_OUTPUT
            START_OUTPUT=$(docker start ${CONTAINER} 2>&1) \
                || log_message "  it could not be started again (expected if ${MASTER_CONTAINER} got a new id): ${START_OUTPUT}"
        fi
    else
        log_message "✗ ERROR: Failed to recreate ${CONTAINER}; the previous container is kept as ${BACKUP}"
    fi
}

log_message "ContainerNetwork AutoFix (CNAF) starting..."
if [ ${#MASTERS[@]} -eq 1 ]; then
    log_message "Master Container: ${MASTERS[0]}"
else
    log_message "Master Containers: ${MASTERS[*]}"
fi
log_message "Restart Wait Time: ${RESTART_WAIT_TIME}s (only for a master without a healthcheck)"
log_message "Master Health Timeout: ${MASTER_HEALTH_TIMEOUT}s"
log_message "Max Retries: ${MAX_RETRIES}"
log_message "Restart Stopped Dependents: ${RESTART_STOPPED_DEPENDENTS}"
log_message "Skip Compose Dependents: ${SKIP_COMPOSE_DEPENDENTS}"
log_message "Recreate Compose Dependents: ${RECREATE_COMPOSE_DEPENDENTS}"
log_message "Fix Stranded On Start: ${FIX_STALE_ON_START}"
rotate_log

# Wait for the masters to be ready with retry logic. CNAF goes on as soon as
# all of them are there, or with the ones it found once the retries run out.
RETRY_COUNT=0
log_message "Waiting for ${MASTERS[*]} to be ready..."

MISSING=()
while true; do
    MISSING=()
    for m in "${MASTERS[@]}"; do
        [ -n "${MASTER_ID[$m]}" ] && continue
        id=$(get_container_id "${m}")
        if [ -n "${id}" ]; then
            MASTER_ID[$m]=${id}
            log_message "✓ ${m} found! ID: ${id:0:12}..."
        else
            MISSING+=("${m}")
        fi
    done
    [ ${#MISSING[@]} -eq 0 ] && break
    RETRY_COUNT=$((RETRY_COUNT + 1))
    [ $RETRY_COUNT -gt $MAX_RETRIES ] && break
    log_message "Waiting for ${MISSING[*]}... (attempt ${RETRY_COUNT}/${MAX_RETRIES})"
    sleep ${RETRY_DELAY}
done

for m in "${MISSING[@]}"; do
    log_message "✗ ERROR: ${m} not found after ${MAX_RETRIES} attempts."
    # A name that does not match any container is the common cause, and the
    # old message did not help anyone spot it. Show what does exist, and call
    # out a container whose name differs only in capitalisation, which looks
    # correct at a glance.
    CASE_MATCH=$(docker ps -a --format '{{.Names}}' 2>/dev/null \
        | grep -ix -- "${m}" | head -1)
    if [ -n "${CASE_MATCH}" ]; then
        log_message "  Did you mean '${CASE_MATCH}'? Container names are case sensitive."
    else
        log_message "  MASTER_CONTAINER includes '${m}'. Containers on this host:"
        docker ps -a --format '{{.Names}}' 2>/dev/null | sort | head -25 \
            | while read -r n; do log_message "    ${n}"; done
        log_message "  Set MASTER_CONTAINER to those names exactly, including capitalisation."
    fi
done
if [ ${#MISSING[@]} -eq ${#MASTERS[@]} ]; then
    log_message "Exiting."
    exit 1
fi
if [ ${#MISSING[@]} -gt 0 ]; then
    log_message "Going on with the masters that were found. ${MISSING[*]} is watched too, and its dependents are handled when it starts."
fi

# startup_check looks after one master's dependents when CNAF starts.
startup_check() {
    MASTER_CONTAINER=$1
    local CURRENT_MASTER_ID INITIAL_DEPENDENTS STARTUP_STALE CONTAINER

    # Read the id again: with another master missing, the retry loop can run
    # for minutes after this one was found, and it may have been recreated
    # in the meantime. An old id here would make this check, and the next
    # pass, look for the dependents in the wrong place.
    CURRENT_MASTER_ID=$(get_container_id "${MASTER_CONTAINER}")
    MASTER_ID[$MASTER_CONTAINER]=${CURRENT_MASTER_ID}
    if [ -z "${CURRENT_MASTER_ID}" ]; then
        log_message "⚠ ${MASTER_CONTAINER} is gone again, its dependents are handled when it starts"
        return 0
    fi

    INITIAL_DEPENDENTS=$(get_dependent_containers ${CURRENT_MASTER_ID})
    if [ -n "$INITIAL_DEPENDENTS" ]; then
        log_message "Found dependent containers of ${MASTER_CONTAINER}: ${INITIAL_DEPENDENTS}"
    else
        log_message "No dependent containers of ${MASTER_CONTAINER} found (yet)"
    fi

    # Containers stranded on a namespace that no longer exists have no
    # network at all, so fixing them at startup can only help: it covers the
    # case where the master changed while CNAF was not running. Set
    # FIX_STALE_ON_START=false to only report them.
    STARTUP_STALE=$(get_stale_dependents ${CURRENT_MASTER_ID})
    # A plain restart of the master while CNAF was down keeps its id, so the
    # check above does not see it, but the dependents that kept running are
    # cut off from its new namespace. They are on our master's id, so they
    # are ours to fix.
    for CONTAINER in ${INITIAL_DEPENDENTS}; do
        # Could not start because the master was not running. If it still is
        # not, its next start brings CNAF back here.
        if start_was_blocked "${CONTAINER}"; then
            [ "$(docker inspect "${MASTER_CONTAINER}" --format '{{.State.Status}}' 2>/dev/null)" = "running" ] \
                && STARTUP_STALE="${STARTUP_STALE} ${CONTAINER}"
            continue
        fi
        [ "$(docker inspect ${CONTAINER} --format '{{.State.Status}}' 2>/dev/null)" = "running" ] || continue
        joined_current_namespace ${CONTAINER} ${CURRENT_MASTER_ID} && continue
        log_message "  ${CONTAINER} was started before ${MASTER_CONTAINER}'s current start, so it is not in its network"
        STARTUP_STALE="${STARTUP_STALE} ${CONTAINER}"
    done
    STARTUP_STALE=$(printf '%s\n' ${STARTUP_STALE} | sort -u | tr '\n' ' ' | sed 's/ *$//')
    if [ -n "${STARTUP_STALE}" ]; then
        log_message "Stranded containers found at startup: ${STARTUP_STALE}"
        if [ "${FIX_STALE_ON_START}" = "true" ]; then
            for CONTAINER in ${STARTUP_STALE}; do
                process_dependent ${CONTAINER} ${CURRENT_MASTER_ID}
            done
        else
            log_message "  FIX_STALE_ON_START=false, leaving them as they are"
        fi
    fi
}

for m in "${MASTERS[@]}"; do
    [ -n "${MASTER_ID[$m]}" ] && startup_check "${m}"
done

# Masters waiting for their pass, in the order they started. A master that
# starts while another one's pass runs is queued, not lost.
QUEUE=()
declare -A QUEUED
queue_master() {
    is_master "$1" || return 0
    [ -n "${QUEUED[$1]}" ] && return 0
    QUEUED[$1]=1
    QUEUE+=("$1")
}

# handle_master_start runs one pass for a master that started: wait until it
# is ready, then recreate the dependents that are not in its new network.
handle_master_start() {
    MASTER_CONTAINER=$1
    local CURRENT_MASTER_ID=${MASTER_ID[$1]} NEW_MASTER_ID PASS_START FOLDED name
    local BROKEN_CONTAINERS STALE_CONTAINERS UNJOINED_CONTAINERS CONTAINER

    log_message "${MASTER_CONTAINER} started"

    # One pass per restart, not one per start event. Updating the master can
    # start it more than once in quick succession, and each queued event used
    # to run its own pass against containers the previous pass, or Unraid,
    # had just recreated. Events that arrive while we wait are folded into
    # this pass; if any did, the master started again, so wait again. Starts
    # of another master are queued for their own pass.
    # A master that keeps restarting would keep this loop going for ever, so
    # stop folding after twice the health timeout and act on what is there.
    PASS_START=${SECONDS}
    while true; do
        wait_for_master
        FOLDED=0
        while read -r -t 1 name; do
            if [ "${name}" = "${MASTER_CONTAINER}" ]; then
                FOLDED=$((FOLDED + 1))
            else
                queue_master "${name}"
            fi
        done
        [ "${FOLDED}" -eq 0 ] && break
        log_message "${MASTER_CONTAINER} started ${FOLDED} more time(s) while CNAF waited, handling it all in one pass"
        if [ $((SECONDS - PASS_START)) -ge $((MASTER_HEALTH_TIMEOUT * 2)) ]; then
            log_message "⚠ ${MASTER_CONTAINER} keeps restarting, going ahead without waiting any longer"
            break
        fi
    done

    # Never act on a master that is not there. Dependents would be removed
    # and could not be recreated, and an empty id would make the next pass
    # match every container:* network mode on the host. The next start
    # event brings CNAF back here.
    if [ "$(docker inspect "${MASTER_CONTAINER}" --format '{{.State.Status}}' 2>/dev/null)" != "running" ] \
        || [ -z "$(get_container_id ${MASTER_CONTAINER})" ]; then
        log_message "⚠ ${MASTER_CONTAINER} is not running, leaving its dependents alone until it starts again"
        return 0
    fi

    NEW_MASTER_ID=$(get_container_id ${MASTER_CONTAINER})
    log_message "New ${MASTER_CONTAINER} ID: ${NEW_MASTER_ID:0:12}..."

    BROKEN_CONTAINERS=$(get_dependent_containers ${CURRENT_MASTER_ID})
    # Pick up anything left stranded on a namespace that no longer exists, so
    # one missed cycle is not permanent.
    STALE_CONTAINERS=$(get_stale_dependents ${NEW_MASTER_ID} ${CURRENT_MASTER_ID})
    if [ -n "${STALE_CONTAINERS}" ]; then
        log_message "Also found stranded containers from an earlier cycle: ${STALE_CONTAINERS}"
        # The two sets overlap: once the old master is gone, its dependents are
        # stranded by definition. Deduplicate, or each one is torn down and
        # rebuilt twice in the same pass.
        BROKEN_CONTAINERS=$(printf '%s\n' ${BROKEN_CONTAINERS} ${STALE_CONTAINERS} | sort -u | tr '\n' ' ')
    fi

    # With a new id, the dependents something else already rebuilt on it. With
    # the same id they are all in the list above.
    if [ "${NEW_MASTER_ID}" != "${CURRENT_MASTER_ID}" ]; then
        UNJOINED_CONTAINERS=$(get_unjoined_dependents ${NEW_MASTER_ID})
        if [ -n "${UNJOINED_CONTAINERS}" ]; then
            log_message "On the current ${MASTER_CONTAINER} but not in its network: ${UNJOINED_CONTAINERS}"
            BROKEN_CONTAINERS=$(printf '%s\n' ${BROKEN_CONTAINERS} ${UNJOINED_CONTAINERS} | sort -u | tr '\n' ' ')
        fi
    fi

    if [ -z "$BROKEN_CONTAINERS" ]; then
        log_message "No containers to fix."
    else
        log_message "Found broken containers: ${BROKEN_CONTAINERS}"

        for CONTAINER in ${BROKEN_CONTAINERS}; do
            process_dependent ${CONTAINER} ${NEW_MASTER_ID}
        done
    fi

    MASTER_ID[$MASTER_CONTAINER]=${NEW_MASTER_ID}
    log_message "All dependent containers of ${MASTER_CONTAINER} processed."
    rotate_log
}

# Run the events pipeline as a background job so that bash's main thread
# is free to receive signals. Without this, bash blocks waiting for the
# foreground pipeline and defers SIGTERM until the pipeline returns,
# which never happens because docker events runs forever. Result: docker
# stop has to wait the full --stop-timeout (default 10s) and then SIGKILL.
#
# With background + wait, the trap below fires immediately on SIGTERM
# (because the wait builtin IS signal-interruptible, unlike foreground
# pipelines), kills the pipeline children, and exits cleanly within ~1s.
#
# One docker events stream covers every master: several container filters
# match any of them. Each line is the name of the master that started.
EVENT_FILTERS=()
for m in "${MASTERS[@]}"; do
    EVENT_FILTERS+=(--filter "container=${m}")
done
docker events "${EVENT_FILTERS[@]}" --filter 'event=start' --format '{{.Actor.Attributes.name}}' | while read -r name
do
    queue_master "${name}"
    while [ ${#QUEUE[@]} -gt 0 ]; do
        m=${QUEUE[0]}
        QUEUE=("${QUEUE[@]:1}")
        unset "QUEUED[$m]"
        handle_master_start "${m}"
    done
done &

PIPELINE_PID=$!

# SIGTERM/SIGINT handler: kill the pipeline subshell, which closes the pipe
# to docker events, which then dies. Then exit cleanly.
shutdown_handler() {
    log_message "Shutdown signal received — stopping event watcher..."
    kill "$PIPELINE_PID" 2>/dev/null
    # Also kill any straggling docker events processes (defensive)
    pkill -P $$ -f "docker events" 2>/dev/null || true
    log_message "CNAF stopped cleanly."
    exit 0
}
trap shutdown_handler TERM INT

# wait IS signal-interruptible (unlike foreground pipelines), so SIGTERM
# will return immediately and trigger shutdown_handler.
wait "$PIPELINE_PID"

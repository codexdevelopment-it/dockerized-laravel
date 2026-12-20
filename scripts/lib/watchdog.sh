#!/usr/bin/env bash
# =============================================================================
# Watchdog: a small container started next to every production stack. The fleet
# panel (fleet/ in the toolkit repo) reads versions and pending updates from it
# and launches ./dock deploy / patch / restart and host upgrades through it.
#
# SECURITY: it runs privileged with the host's pid namespace, so its key is
# equivalent to root on the server. It is only started on a Tailscale address
# (100.64.0.0/10); the key lives in .git/dock/watchdog.key (0600), never in
# .env, argv, an image or a container's environment.
#
# watchdog_ensure (start/restart/deploy/patch) creates the key, picks a port
# and makes sure the image is there. It never fails the command: without
# Tailscale or the image the stack starts without watchdog.
#
# Relies on dock: require_env, require_env_light, dock_state_dir, env_path,
# short_path, compose, port_in_use.
# =============================================================================

[[ -n "${_WATCHDOG_LOADED:-}" ]] && return 0
_WATCHDOG_LOADED=1

SCRIPT_LIB_DIR="${SCRIPT_LIB_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"
source "${SCRIPT_LIB_DIR}/colors.sh"
source "${SCRIPT_LIB_DIR}/utils.sh"
source "${SCRIPT_LIB_DIR}/env.sh"

WATCHDOG_DEFAULT_VERSION="0.2.0"
WATCHDOG_FIRST_PORT=9700

watchdog_key_file()  { echo "$(dock_state_dir)/watchdog.key"; }
watchdog_container() { echo "${CONTAINER_NAME}-watchdog"; }
watchdog_image()     { echo "${WATCHDOG_IMAGE:-ghcr.io/codexdevelopment-it/dock-watchdog}:${WATCHDOG_VERSION:-$WATCHDOG_DEFAULT_VERSION}"; }

# On for production servers (Linux); WATCHDOG=true/false in .env decides otherwise.
watchdog_wanted() {
    _is_false "${WATCHDOG:-}" && return 1
    _is_true "${WATCHDOG:-}" && return 0
    is_production_env && [[ "$(uname -s)" == "Linux" ]]
}

# is_tailnet_ip <ip>: IPv4 in 100.64.0.0/10.
is_tailnet_ip() {
    [[ "$1" =~ ^100\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$ ]] || return 1
    (( 10#${BASH_REMATCH[1]} >= 64 && 10#${BASH_REMATCH[1]} <= 127 \
        && 10#${BASH_REMATCH[2]} <= 255 && 10#${BASH_REMATCH[3]} <= 255 ))
}

# Address to listen on: WATCHDOG_BIND, else this machine's Tailscale IPv4.
# Fails (printing nothing) when there is none or it isn't a tailnet address.
watchdog_bind_ip() {
    local ip="${WATCHDOG_BIND:-}"
    if [[ -z "$ip" ]] && command_exists tailscale; then
        ip="$(tailscale ip -4 2>/dev/null | head -n1)"
    fi
    if [[ -z "$ip" ]] && command_exists ip; then
        ip="$(ip -4 -o addr show tailscale0 2>/dev/null | awk '{ sub(/\/.*/, "", $4); print $4; exit }')"
    fi
    is_tailnet_ip "$ip" || return 1
    echo "$ip"
}

# Exported for compose/watchdog.yml. The address is looked up once per run
# (DOCK_WATCHDOG_BIND stays set across deploy's re-exec).
watchdog_prepare_env() {
    if ! watchdog_wanted; then
        DOCK_WATCHDOG_BIND=""
    elif [[ -z "${DOCK_WATCHDOG_BIND:-}" ]]; then
        DOCK_WATCHDOG_BIND="$(watchdog_bind_ip)"
    fi
    # The watchdog follows host paths through /proc/1/root: no symlinks.
    DOCK_PROJECT_ROOT="$(cd "$PROJECT_ROOT" && pwd -P)"
    DOCK_ENV_FILE_ABS="$(abs_path "${DOCK_ENV_FILE:-.env}" "$DOCK_PROJECT_ROOT")"
    # Jobs run as the owner of the checkout (the user git and dock expect).
    DOCK_HOST_UID="$(_owner_field 3)"
    DOCK_HOST_GID="$(_owner_field 4)"
    export DOCK_WATCHDOG_BIND DOCK_PROJECT_ROOT DOCK_ENV_FILE_ABS DOCK_HOST_UID DOCK_HOST_GID
}

_owner_field() { ls -nd "$PROJECT_ROOT" | awk -v f="$1" '{ print $f }'; }

# The compose file is added only when the container can work.
watchdog_enabled() {
    watchdog_wanted && [[ -n "${DOCK_WATCHDOG_BIND:-}" && -z "${DOCK_WATCHDOG_SKIP:-}" && -s "$(watchdog_key_file)" ]]
}

_watchdog_write_key() {
    local file
    file="$(watchdog_key_file)"
    mkdir -p "$(dock_state_dir)" || return 1
    # Written in place: the running container has this inode mounted, and reads
    # it on every request. base64url, so it fits in the dockwatch:// string.
    (umask 077; random_base64 32 | tr '+/' '-_' | tr -d '=' > "$file") || return 1
    chmod 600 "$file"
}

_watchdog_skip() {
    DOCK_WATCHDOG_SKIP=1
    export DOCK_WATCHDOG_SKIP
    print_warning "Watchdog not started: $*"
}

# Key, port and image. Always returns 0: the app matters more.
watchdog_ensure() {
    local port env_file
    watchdog_wanted || return 0
    prepare_compose_env
    # Missing Tailscale / wrong WATCHDOG_BIND: reported by config_risks.
    [[ -n "$DOCK_WATCHDOG_BIND" ]] || return 0
    if [[ ! -d "${PROJECT_ROOT}/.git" ]]; then
        _watchdog_skip "${PROJECT_ROOT} is not a git checkout (its key lives in .git/dock/)"
        return 0
    fi
    if [[ ! -s "$(watchdog_key_file)" ]] && ! _watchdog_write_key; then
        _watchdog_skip "can't write $(short_path "$(watchdog_key_file)")"
        return 0
    fi
    if [[ -z "${WATCHDOG_PORT:-}" ]]; then
        port=$WATCHDOG_FIRST_PORT
        while port_in_use "$port" && (( port < WATCHDOG_FIRST_PORT + 100 )); do port=$((port + 1)); done
        env_file="$(env_path)"
        set_env_value "$env_file" WATCHDOG_PORT "$port"
        export WATCHDOG_PORT="$port"
    fi
    # Checked here: a registry problem in `compose up` would stop the app too.
    if ! docker image inspect "$(watchdog_image)" >/dev/null 2>&1 \
        && ! docker pull -q "$(watchdog_image)" >/dev/null 2>&1; then
        _watchdog_skip "can't pull $(watchdog_image) (WATCHDOG=false in .env disables it)"
    fi
    return 0
}

# String to paste in the panel. Holds the key.
watchdog_dsn() { echo "dockwatch://${DOCK_WATCHDOG_BIND}:${WATCHDOG_PORT}#$(cat "$(watchdog_key_file)")"; }

# -----------------------------------------------------------------------------
# Commands
# -----------------------------------------------------------------------------

_watchdog_require() {
    require_env_light || return 1
    prepare_compose_env
    if ! watchdog_wanted; then
        print_error "The watchdog is off here (it runs on production Linux servers; WATCHDOG=true forces it, WATCHDOG=false disables it)"
        return 1
    fi
    if [[ -z "$DOCK_WATCHDOG_BIND" ]]; then
        print_error "No Tailscale address on this machine: install Tailscale, run 'tailscale up', then ./dock restart"
        return 1
    fi
    if [[ ! -s "$(watchdog_key_file)" || -z "${WATCHDOG_PORT:-}" ]]; then
        print_error "The watchdog was never started here: ./dock deploy (or ./dock start)"
        return 1
    fi
}

cmd_watchdog_status() {
    local state
    require_env_light || return 1
    prepare_compose_env
    print_header "Watchdog · ${APP_NAME:-$CONTAINER_NAME}"
    if ! watchdog_wanted; then
        print_kv "State" "off (WATCHDOG=true in .env forces it)"
        return 0
    fi
    state="$(docker inspect -f '{{.State.Status}}{{if .State.Health}} ({{.State.Health.Status}}){{end}}' "$(watchdog_container)" 2>/dev/null)"
    print_kv "State" "${state:-not running}"
    print_kv "Address" "${DOCK_WATCHDOG_BIND:-no Tailscale address found}:${WATCHDOG_PORT:-not assigned yet}"
    print_kv "Image" "$(watchdog_image)"
    if [[ -s "$(watchdog_key_file)" ]]; then
        print_kv "Key" "$(short_path "$(watchdog_key_file)")"
        print_info "Add it to the panel: ./dock watchdog info"
    else
        print_kv "Key" "not created yet (./dock deploy)"
    fi
}

cmd_watchdog_info() {
    _watchdog_require || return 1
    is_container_running "$(watchdog_container)" || print_warning "The watchdog container is not running: ./dock restart" >&2
    print_warning "This string gives root on this server to whoever is on your tailnet: paste it in the panel only" >&2
    watchdog_dsn
}

cmd_watchdog_rotate_key() {
    _watchdog_require || return 1
    confirm "Replace the key? The panel loses access until you update it" || return 1
    _watchdog_write_key || { print_error "Can't write $(watchdog_key_file)"; return 1; }
    print_success "New key active. Update the server in the panel with:" >&2
    watchdog_dsn
}

cmd_watchdog() {
    local sub="${1:-status}"
    [[ $# -gt 0 ]] && shift
    case "$sub" in
        status)         cmd_watchdog_status ;;
        info)           cmd_watchdog_info ;;
        rotate-key)     cmd_watchdog_rotate_key ;;
        logs|log)       cmd_logs watchdog "$@" ;;
        help|-h|--help) show_command_help watchdog ;;
        *)
            print_error "Unknown watchdog command: ${sub}"
            print_info "./dock help watchdog"
            return 1 ;;
    esac
}

# doctor section: uses its _ok/_warn/_fail/_note.
watchdog_doctor() {
    local ip="${DOCK_WATCHDOG_BIND:-}" image
    if ! watchdog_wanted; then
        _note "Off"
        return
    fi
    if [[ -z "$ip" ]]; then
        _note "Not started: no Tailscale address (see the warnings above)"
        return
    fi
    _ok "Tailscale address ${ip}"
    [[ -d /run/systemd/system ]] && _ok "systemd available (jobs)" || _warn "No systemd: the panel can only read, not deploy or patch"
    if [[ -s "$(watchdog_key_file)" ]]; then
        [[ "$(ls -n "$(watchdog_key_file)" | awk '{print $1}')" == "-rw-------"* ]] \
            && _ok "Key is 600" || _fail "Key readable by others: chmod 600 $(short_path "$(watchdog_key_file)")"
    else
        _warn "No key yet (./dock deploy creates it)"
    fi
    if is_container_running "$(watchdog_container)"; then
        image="$(docker inspect -f '{{.Config.Image}}' "$(watchdog_container)" 2>/dev/null)"
        case "$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{end}}' "$(watchdog_container)" 2>/dev/null)" in
            unhealthy) _fail "Container unhealthy: ./dock watchdog logs" ;;
            starting)  _warn "Container starting (${image})" ;;
            *)         _ok "Listening on ${ip}:${WATCHDOG_PORT:-?} (${image})" ;;
        esac
    else
        _warn "Container not running (./dock restart)"
        [[ -n "${WATCHDOG_PORT:-}" ]] && port_in_use "$WATCHDOG_PORT" \
            && _fail "Port ${WATCHDOG_PORT} is taken by something else: change WATCHDOG_PORT in .env"
    fi
    # ufw status needs root; its config files don't always.
    if command_exists ufw && grep -qi '^ENABLED=yes' /etc/ufw/ufw.conf 2>/dev/null; then
        if grep -qs 'tailscale0' /etc/ufw/user.rules; then
            _ok "ufw has rules for tailscale0"
        else
            _note "ufw is on: if the panel can't connect, sudo ufw allow in on tailscale0"
        fi
    fi
}

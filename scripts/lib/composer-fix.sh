#!/usr/bin/env bash
# =============================================================================
# ./dock composer-fix: update composer.lock to get rid of the packages with known
# vulnerabilities, check that the image builds, push the result to a new branch.
# --laravel: only laravel/framework and what it needs, never a new major version.
# --laravel --merge: pushed to BRANCH instead, fast-forward only.
#
# The running app and the checkout are never touched: everything happens in a
# git worktree of origin/BRANCH under .git/dock/. composer.json doesn't change,
# so its constraints hold. Composer runs in the app's image (same PHP and
# extensions) without scripts and plugins: no code of the project or of the new
# packages runs with access to the host or to .env.
#
# Relies on dock: require_env, env_path, dock_state_dir, deploy_lock, compose.
# =============================================================================

[[ -n "${_COMPOSER_FIX_LOADED:-}" ]] && return 0
_COMPOSER_FIX_LOADED=1

SCRIPT_LIB_DIR="${SCRIPT_LIB_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"
source "${SCRIPT_LIB_DIR}/colors.sh"
source "${SCRIPT_LIB_DIR}/utils.sh"
source "${SCRIPT_LIB_DIR}/docker.sh"
source "${SCRIPT_LIB_DIR}/ui.sh"

composer_fix_dir() { echo "$(dock_state_dir)/composer-fix"; }

# _cfix_run <cmd...>: one-off container of the app's image on the worktree.
_cfix_run() {
    local auth=() bin="$1"
    shift
    [[ -f "${PROJECT_ROOT}/auth.json" ]] && auth=(-v "${PROJECT_ROOT}/auth.json:/tmp/composer/auth.json:ro")
    docker run --rm -i --user "$(id -u):$(id -g)" --security-opt no-new-privileges --cap-drop ALL \
        -e COMPOSER_HOME=/tmp/composer -e COMPOSER_MEMORY_LIMIT=-1 -e COMPOSER_NO_INTERACTION=1 \
        -e COMPOSER_ALLOW_SUPERUSER=1 "${auth[@]+"${auth[@]}"}" \
        -v "$(composer_fix_dir):/app" -w /app --entrypoint "$bin" "$(app_image)" "$@"
}

# Names of the vulnerable packages, one per line, from `composer audit` JSON on
# stdin. Fails when the input isn't an audit (network error, ...).
# shellcheck disable=SC2016 # PHP, not shell
_CFIX_NAMES='$d = json_decode(stream_get_contents(STDIN), true);
if (!isset($d["advisories"])) { exit(1); }
foreach (array_keys($d["advisories"]) as $p) { if (preg_match("#^[a-z0-9][a-z0-9._-]*/[a-z0-9][a-z0-9._-]*$#D", $p)) { echo $p, "\n"; } }'

# Commit message body. stdin: audit before, audit after, lock before, lock
# after, one base64 line each.
# shellcheck disable=SC2016 # PHP, not shell
_CFIX_REPORT='[$a, $b, $old, $new] = array_map(fn($l) => json_decode(base64_decode($l), true), file("php://stdin"));
$ver = function ($lock) { $v = []; foreach (["packages", "packages-dev"] as $k) { foreach ($lock[$k] ?? [] as $p) { $v[$p["name"]] = ltrim($p["version"], "v"); } } return $v; };
$line = function ($v) { $p = explode(".", $v); return $p[0] === "0" ? "0." . ($p[1] ?? "") : $p[0]; };
$o = $ver($old); $n = $ver($new); $a = $a["advisories"]; $b = $b["advisories"];
$changed = array_filter(array_keys($o + $n), fn($p) => ($o[$p] ?? "") !== ($n[$p] ?? ""));
echo "Packages with known vulnerabilities: ", count($a), " before, ", count($b), " after.\nPackages changed: ", count($changed), ".\n";
$major = array_filter($changed, fn($p) => isset($o[$p], $n[$p]) && $line($o[$p]) !== $line($n[$p]));
if ($major) { echo "\nNew major versions, check these first:\n"; foreach ($major as $p) { echo "- $p {$o[$p]} to {$n[$p]}\n"; } }
echo "\nFixed:\n";
foreach ($a as $p => $l) { if (!isset($b[$p])) { echo "- $p ", $o[$p] ?? "?", isset($n[$p]) ? " to {$n[$p]}" : " removed", " (", count($l), count($l) === 1 ? " advisory" : " advisories", ")\n"; } }
if ($b) { echo "\nStill vulnerable (", $argv[1], "):\n"; foreach ($b as $p => $l) { echo "- $p ", $n[$p] ?? "?", "\n"; } }'

# stdin: lock before, lock after, one base64 line each. Prints the versions of
# Laravel, before and after; fails when a package moved to a new major version.
# shellcheck disable=SC2016 # PHP, not shell
_CFIX_LARAVEL='[$old, $new] = array_map(fn($l) => json_decode(base64_decode($l), true), file("php://stdin"));
$ver = function ($lock) { $v = []; foreach (["packages", "packages-dev"] as $k) { foreach ($lock[$k] ?? [] as $p) { $v[$p["name"]] = ltrim($p["version"], "v"); } } return $v; };
$line = function ($v) { $p = explode(".", $v); return $p[0] === "0" ? "0." . ($p[1] ?? "") : $p[0]; };
$o = $ver($old); $n = $ver($new); $l = "laravel/framework";
if (!isset($o[$l], $n[$l])) { fwrite(STDERR, "laravel/framework is not in composer.lock\n"); exit(1); }
$major = array_filter(array_keys($o), fn($p) => isset($n[$p]) && $line($o[$p]) !== $line($n[$p]));
foreach ($major as $p) { fwrite(STDERR, "$p {$o[$p]} to {$n[$p]} is a new major version\n"); }
if ($major) { exit(1); }
echo $o[$l], " ", $n[$l], "\n";'

# _cfix_audit <file>: saves the audit of composer.lock and prints how many
# packages are vulnerable. composer exits with non-zero when it finds some, so
# the output tells whether it worked.
_cfix_audit() {
    local names
    _cfix_run composer audit --locked --format=json --abandoned=ignore --no-plugins > "$1"
    names="$(_cfix_run php -r "$_CFIX_NAMES" < "$1")" || { echo "composer audit failed" >&2; return 1; }
    printf '%s' "$names" | grep -c .
    return 0
}

_cfix_cleanup() {
    local dir
    dir="$(composer_fix_dir)"
    git worktree remove --force "$dir" >/dev/null 2>&1
    rm -rf "$dir" "${dir}".*
    git worktree prune
}

# --- steps (no prompts) ------------------------------------------------------

_cfix_prepare() {
    local base="$1" branch="$2"
    _cfix_cleanup
    git fetch origin "$base" || return 1
    git worktree add --detach "$(composer_fix_dir)" "origin/${base}" || return 1
    if [[ ! -f "$(composer_fix_dir)/composer.lock" || ! -f "$(composer_fix_dir)/docker/compose/base.yml" ]]; then
        echo "composer.lock and docker/ must be committed on ${base}"
        return 1
    fi
    # Asked now: the rest takes minutes.
    if ! git push --dry-run origin "origin/${base}:refs/heads/${branch}"; then
        echo "This server can't push to origin: it needs a token or deploy key with write access"
        return 1
    fi
}

_cfix_check() {
    _CFIX_BEFORE="$(_cfix_audit "$(composer_fix_dir).before")" || return 1
    step_note "${_CFIX_BEFORE} vulnerable package(s)"
}

# _cfix_report <why some are still vulnerable>
_cfix_report() {
    local dir f
    dir="$(composer_fix_dir)"
    for f in before after lock-before lock-after; do
        base64 < "${dir}.${f}" | tr -d '\n'
        echo
    done > "${dir}.input"
    _cfix_run php -r "$_CFIX_REPORT" -- "$1" < "${dir}.input" > "${dir}.report" || return 1
    cat "${dir}.report"
}

# From the smallest change to the largest; keeps the best result.
_cfix_update() {
    local dir mode left packages=() p args
    dir="$(composer_fix_dir)"
    while IFS= read -r p; do packages+=("$p"); done < <(_cfix_run php -r "$_CFIX_NAMES" < "${dir}.before")
    _CFIX_AFTER="$_CFIX_BEFORE"
    cp "${dir}/composer.lock" "${dir}.lock-before" || return 1
    for mode in targeted full unblocked; do
        cp "${dir}.lock-before" "${dir}/composer.lock" || return 1
        args=(update --with-all-dependencies --no-install --no-scripts --no-plugins --no-progress --no-audit)
        # shellcheck disable=SC2054
        case "$mode" in
            targeted)  echo "== only the vulnerable packages"; args+=("${packages[@]}") ;;
            full)      echo "== every package, within composer.json" ;;
            # composer refuses vulnerable versions: allow those with no fix yet.
            unblocked) echo "== every package, even when some have no fix"; args+=(--no-security-blocking) ;;
        esac
        _cfix_run composer "${args[@]}" || continue
        left="$(_cfix_audit "${dir}.audit")" || return 1
        echo "== ${left} vulnerable package(s) left"
        if (( left < _CFIX_AFTER )); then
            _CFIX_AFTER="$left"
            cp "${dir}/composer.lock" "${dir}.lock-after" && cp "${dir}.audit" "${dir}.after" || return 1
        fi
        (( left == 0 )) && break
    done
    if [[ ! -f "${dir}.lock-after" ]]; then
        echo "composer.json doesn't allow any fixed version: change its constraints in the project"
        return 1
    fi
    cp "${dir}.lock-after" "${dir}/composer.lock" || return 1
    _cfix_report "no fixed version allowed by composer.json" || return 1
    step_note "${_CFIX_AFTER} vulnerable package(s) left"
}

# Version of Laravel on origin/BRANCH: until the next deploy the app runs an
# older one, and the panel offers Deploy instead of the same update.
_cfix_laravel_merged() {
    echo "$_CFIX_TO" > "$(dock_state_dir)/laravel-merged" || print_warning "Can't write $(dock_state_dir)/laravel-merged"
}

# Laravel and its dependencies, changing as little as possible.
_cfix_update_laravel() {
    local dir versions f args
    dir="$(composer_fix_dir)"
    cp "${dir}/composer.lock" "${dir}.lock-before" || return 1
    args=(update laravel/framework --with-dependencies --minimal-changes --no-install --no-scripts --no-plugins --no-progress --no-audit)
    # composer refuses vulnerable versions: allow those with no fix yet.
    _cfix_run composer "${args[@]}" || _cfix_run composer "${args[@]}" --no-security-blocking || return 1
    cp "${dir}/composer.lock" "${dir}.lock-after" || return 1
    versions="$(for f in lock-before lock-after; do base64 < "${dir}.${f}" | tr -d '\n'; echo; done | _cfix_run php -r "$_CFIX_LARAVEL")" \
        || { echo "This update needs more than a minor version: do it in the project"; return 1; }
    _CFIX_FROM="${versions% *}" _CFIX_TO="${versions#* }"
    if [[ "$_CFIX_FROM" == "$_CFIX_TO" ]]; then
        _cfix_laravel_merged
        step_note "Laravel ${_CFIX_FROM}, nothing newer"
        return 0
    fi
    _CFIX_AFTER="$(_cfix_audit "${dir}.after")" || return 1
    _cfix_report "not part of this update" || return 1
    step_note "Laravel ${_CFIX_FROM} to ${_CFIX_TO}"
}

# Same build as a deploy (composer install, package discovery, assets, views)
# under another name, so the image in use stays.
_cfix_build() (
    live="$(app_image)"
    PROJECT_ROOT="$(composer_fix_dir)"
    CONTAINER_NAME="${CONTAINER_NAME}-composer-fix"
    export PROJECT_ROOT CONTAINER_NAME
    if compose config | grep -qE "^ +image: [\"']?${live}[\"']?$"; then
        echo "docker/compose/project.yml sets a fixed image name for the app: the build would replace the one in use"
        exit 1
    fi
    compose build app
    rc=$?
    docker image rm "$(app_image)" >/dev/null 2>&1
    exit $rc
)

# _cfix_push <branch> [base]: with a base, straight to it. Never forced: when it
# moved during the build, or is protected, the new branch is pushed instead.
_cfix_push() {
    local branch="$1" base="${2:-}" dir id=() title="Update Composer packages with known vulnerabilities"
    [[ -n "$_CFIX_TO" ]] && title="Update Laravel to ${_CFIX_TO}"
    dir="$(composer_fix_dir)"
    git config user.email >/dev/null || id=(-c user.name=dock -c user.email=dock@localhost)
    { echo "$title"; echo; cat "${dir}.report"; } > "${dir}.message"
    git -C "$dir" add composer.lock || return 1
    # Hooks of the project are made for developers' machines.
    git -C "$dir" -c core.hooksPath=/dev/null "${id[@]+"${id[@]}"}" commit -q -F "${dir}.message" -- composer.lock || return 1
    _CFIX_COMMIT="$(git -C "$dir" rev-parse --short HEAD)"
    if [[ -n "$base" ]]; then
        if git -C "$dir" -c core.hooksPath=/dev/null push origin "HEAD:refs/heads/${base}"; then
            _CFIX_MERGED=true
            _cfix_laravel_merged
            step_note "${base} is now ${_CFIX_COMMIT}"
            return 0
        fi
        print_warning "origin refused the push to ${base} (protected, or changed meanwhile): pushing ${branch} instead"
    fi
    # GitLab and GitHub answer with the link that opens the merge request.
    git -C "$dir" -c core.hooksPath=/dev/null push origin "HEAD:refs/heads/${branch}" > "${dir}.push" 2>&1
    local rc=$?
    cat "${dir}.push"
    _CFIX_LINK="$(grep -oE 'https?://[^[:space:]]+(merge_requests/new|/pull/new)[^[:space:]]*' "${dir}.push" | head -n1)"
    return $rc
}

# -----------------------------------------------------------------------------

cmd_composer_fix() {
    local base branch started rc laravel=false merge=false what="Update composer.lock"
    while [[ $# -gt 0 ]]; do
        case "$1" in
            --laravel) laravel=true what="Update Laravel within its major version" ;;
            --merge)   merge=true ;;
            -h|--help) show_command_help composer-fix; return 0 ;;
            *) print_error "Unknown option for composer-fix: $1"; return 1 ;;
        esac
        shift
    done
    if [[ "$merge" == "true" && "$laravel" != "true" ]]; then
        print_error "--merge works only with --laravel: other updates need a test before they reach the branch"
        return 1
    fi
    cd "$PROJECT_ROOT" || return 1
    if [[ ! -d .git ]]; then
        print_error "${PROJECT_ROOT} is not a git checkout"
        return 1
    fi
    require_env deploy || return 1
    if is_local_env; then
        print_error "composer-fix is for staging/production. Locally: ./dock composer update"
        return 1
    fi
    check_docker || return 1
    if ! app_image_exists; then
        print_error "No image $(app_image) yet: ./dock deploy first"
        return 1
    fi
    acquire_lock "$(deploy_lock)" "deploy" || return 1

    base="${BRANCH:-$(git rev-parse --abbrev-ref HEAD)}"
    branch="security/$([[ "$laravel" == "true" ]] && echo laravel || echo composer)-$(date -u +%Y-%m-%d-%H%M%S)"
    if [[ "$merge" == "true" && "$base" == "HEAD" ]]; then
        print_error "The checkout is not on a branch: set BRANCH in .env"
        return 1
    fi
    print_header "Composer fix · ${APP_NAME:-$CONTAINER_NAME}"
    print_kv "From" "origin/${base}"
    if [[ "$merge" == "true" ]]; then
        print_kv "Merge into" "$base"
        print_info "The running app is not changed until the next deploy"
        confirm "${what} and push it to ${base}?" || return 1
    else
        print_kv "New branch" "$branch"
        print_info "The running app and ${base} are not changed"
        confirm "${what} and push it to the new branch?" || return 1
    fi

    started="$(date +%s)"
    export GIT_TERMINAL_PROMPT=0
    steps_begin 5
    _cfix_steps "$base" "$branch" "$laravel" "$merge"
    rc=$?
    ui_cursor_show
    if [[ $rc -eq 0 && -z "$_CFIX_COMMIT" && "$laravel" == "true" ]]; then
        print_success "Laravel ${_CFIX_FROM} is the newest version composer.json allows: nothing to do"
    elif [[ $rc -eq 0 && -z "$_CFIX_COMMIT" ]]; then
        print_success "No known vulnerabilities in composer.lock: nothing to do"
    elif [[ $rc -eq 0 ]]; then
        _is_quiet || { print_nl; cat "$(composer_fix_dir).report"; }
        if [[ "$_CFIX_MERGED" == "true" ]]; then
            print_done_box "Merged into ${base}" $(( $(date +%s) - started )) ok "Laravel|${_CFIX_FROM} to ${_CFIX_TO} (${_CFIX_COMMIT})" \
                "Vulnerable|${_CFIX_BEFORE} packages before, ${_CFIX_AFTER} after" \
                "Next|./dock deploy puts it online"
        else
            print_done_box "Branch pushed" $(( $(date +%s) - started )) ok "Branch|${branch} (${_CFIX_COMMIT})" \
                "Vulnerable|${_CFIX_BEFORE} packages before, ${_CFIX_AFTER} after" \
                "Next|open a merge request into ${base}, try it in staging, merge, deploy"
            [[ -n "$_CFIX_LINK" ]] && print_msg "  ${_CFIX_LINK}"
        fi
    fi
    _cfix_cleanup
    return $rc
}

_cfix_steps() {
    _CFIX_BEFORE="" _CFIX_AFTER="" _CFIX_COMMIT="" _CFIX_LINK="" _CFIX_FROM="" _CFIX_TO="" _CFIX_MERGED=""
    ui_cursor_hide
    run_step "Preparing a copy of origin/$1, checking write access" _cfix_prepare "$1" "$2" || return 1
    run_step "Looking for known vulnerabilities" _cfix_check || return 1
    if [[ "$3" == "true" ]]; then
        run_step "Updating Laravel in composer.lock" _cfix_update_laravel || return 1
        [[ "$_CFIX_FROM" == "$_CFIX_TO" ]] && return 0
    else
        [[ "$_CFIX_BEFORE" == "0" ]] && return 0
        run_step "Updating composer.lock" _cfix_update || return 1
    fi
    run_step "Building the app image with it (not started)" _cfix_build || return 1
    if [[ "$4" == "true" ]]; then
        run_step "Merging into $1" _cfix_push "$2" "$1"
    else
        run_step "Pushing $2" _cfix_push "$2"
    fi
}

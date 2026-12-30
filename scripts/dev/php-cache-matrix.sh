#!/usr/bin/env bash
# Build matrix of .github/workflows/php-cache.yml: the newest release of every
# supported PHP line, for php-fpm and for the default FrankenPHP. Tags match
# DOCK_PHP_CACHE in scripts/lib/env.sh.
set -euo pipefail
cd "$(dirname "$0")/../.."

LINES="8.2 8.3 8.4 8.5"
FRANKENPHP="$(sed -n 's/.*FRANKENPHP_VERSION:-\([0-9.]*\)}-php.*/\1/p' scripts/lib/env.sh | head -n1)"
[[ -n "$FRANKENPHP" ]] || { echo "no FrankenPHP version in env.sh" >&2; exit 1; }

# newest <repository> <tag prefix> <line>: newest X.Y.Z with a <prefix>X.Y.Z<suffix> tag
newest() {
    curl -fsSL --retry 4 "https://hub.docker.com/v2/repositories/$1/tags?page_size=100&name=$2$3." \
        | jq -r '.results[].name' | sed -n "s/^${2//./\\.}\\(${3//./\\.}\\.[0-9]*\\)$4\$/\\1/p" | sort -t. -k3,3n | tail -n1
}

rows=()
for line in $LINES; do
    v="$(newest library/php "" "$line" -fpm-trixie)"
    [[ -n "$v" ]] || { echo "no PHP ${line} image" >&2; exit 1; }
    rows+=("{\"php\":\"$v\",\"base\":\"php:$v-fpm-trixie\",\"tag\":\"$v-fpm\"}")
    v="$(newest dunglas/frankenphp "${FRANKENPHP}-php" "$line" -trixie)"
    [[ -z "$v" ]] || rows+=("{\"php\":\"$v\",\"base\":\"dunglas/frankenphp:${FRANKENPHP}-php$v-trixie\",\"tag\":\"$v-frankenphp${FRANKENPHP}\"}")
done
printf 'matrix=[%s]\n' "$(IFS=,; echo "${rows[*]}")"

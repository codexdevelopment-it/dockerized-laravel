package watchdog

import (
	"regexp"
	"strings"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/api"
)

// "Inst libssl3 [3.0.1-1] (3.0.2-1 Debian-Security:13/stable-security [amd64])"
var aptInstRe = regexp.MustCompile(`^Inst (\S+) (?:\[([^\]]+)\] )?\((\S+) ?([^)]*)\)`)

// parseApt reads the output of `apt-get -s upgrade`.
func parseApt(out string) []api.Package {
	pkgs := []api.Package{}
	for line := range strings.Lines(out) {
		if m := aptInstRe.FindStringSubmatch(line); m != nil {
			pkgs = append(pkgs, api.Package{Name: m[1], Current: m[2], Available: m[3],
				Security: strings.Contains(strings.ToLower(m[4]), "-security")})
		}
	}
	return pkgs
}

// "(1/3) Upgrading musl (1.2.5-r0 -> 1.2.5-r1)"
var apkRe = regexp.MustCompile(`Upgrading (\S+) \((\S+) -> ([^)]+)\)`)

// parseApk reads the output of `apk upgrade --simulate`. Alpine doesn't flag
// security fixes.
func parseApk(out string) []api.Package {
	pkgs := []api.Package{}
	for _, m := range apkRe.FindAllStringSubmatch(out, -1) {
		pkgs = append(pkgs, api.Package{Name: m[1], Current: m[2], Available: m[3]})
	}
	return pkgs
}

func countSecurity(pkgs []api.Package) int {
	n := 0
	for _, p := range pkgs {
		if p.Security {
			n++
		}
	}
	return n
}

// packageProbe lists pending OS packages without touching the container's own
// package lists (images ship without them): they go to a temp dir.
const packageProbe = `
run() { if command -v timeout >/dev/null 2>&1; then timeout 180 "$@"; else "$@"; fi; }
if command -v apt-get >/dev/null 2>&1; then
    d=$(mktemp -d) || exit 1
    trap 'rm -rf "$d"' EXIT
    mkdir -p "$d/lists/partial" "$d/cache/archives/partial"
    set -- -o Dir::State::lists="$d/lists" -o Dir::Cache="$d/cache" -o APT::Sandbox::User=root
    run apt-get "$@" -qq update >&2 || exit 1
    echo apt
    run apt-get "$@" -s upgrade
elif command -v apk >/dev/null 2>&1; then
    echo apk
    run apk upgrade --simulate --no-cache
else
    echo none
fi`

package watchdog

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/api"
)

const testKey = "0123456789abcdef0123456789abcdef0123456789a"

func TestCheckBind(t *testing.T) {
	for addr, ok := range map[string]bool{
		"100.64.0.1": true, "100.127.255.254": true, "127.0.0.1": true, "fd7a:115c:a1e0::1": true, "::1": true,
		"100.63.255.255": false, "100.128.0.1": false, "0.0.0.0": false, "::": false, "203.0.113.5": false,
		"10.0.0.1": false, "172.17.0.1": false, "fd00::1": false, "": false, "localhost": false,
	} {
		if _, err := CheckBind(addr); (err == nil) != ok {
			t.Errorf("CheckBind(%q) = %v, want ok=%v", addr, err, ok)
		}
	}
}

func TestAllowedSource(t *testing.T) {
	for _, c := range []struct {
		bind, src string
		ok        bool
	}{
		{"100.64.0.1", "100.100.1.1", true}, {"100.64.0.1", "::ffff:100.100.1.1", true},
		{"100.64.0.1", "fd7a:115c:a1e0::2", true}, {"100.64.0.1", "172.18.0.3", false},
		{"100.64.0.1", "127.0.0.1", false}, {"100.64.0.1", "8.8.8.8", false},
		{"127.0.0.1", "127.0.0.1", true}, {"127.0.0.1", "100.64.0.2", false},
	} {
		if got := AllowedSource(netip.MustParseAddr(c.bind), netip.MustParseAddr(c.src)); got != c.ok {
			t.Errorf("AllowedSource(%s, %s) = %v", c.bind, c.src, got)
		}
	}
}

func TestGuardListenerDropsOutsiders(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// Pretend to be bound to the tailnet: loopback is then an outsider.
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.Listener.Close()
	srv.Listener = NewGuardListener(l, netip.MustParseAddr("100.64.0.1"))
	srv.Start()
	defer srv.Close()
	if res, err := http.Get(srv.URL); err == nil {
		t.Fatalf("got %s, want a closed connection", res.Status)
	}
}

func TestWaitLocalAddr(t *testing.T) {
	if err := WaitLocalAddr(t.Context(), netip.MustParseAddr("127.0.0.1"), 0); err != nil {
		t.Fatal(err)
	}
	if err := WaitLocalAddr(t.Context(), netip.MustParseAddr("100.64.255.254"), 0); err == nil {
		t.Fatal("foreign address accepted")
	}
}

func TestAuth(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	os.WriteFile(key, []byte(testKey+"\n"), 0o600)
	a := newAuth(key)
	now := time.Now()
	a.now = func() time.Time { return now }
	h := a.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	try := func(header string) int {
		r := httptest.NewRequest("GET", "/v1/info", nil)
		r.Header.Set("Authorization", header)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := try("Bearer " + testKey); c != 200 {
		t.Fatalf("right key: %d", c)
	}
	for _, bad := range []string{"", testKey, "Bearer ", "Bearer x", "Basic " + testKey} {
		if c := try(bad); c != 401 {
			t.Errorf("%q: %d, want 401", bad, c)
		}
	}
	if c := try("Bearer " + testKey); c != 429 {
		t.Fatalf("after %d failures: %d, want 429", freeFailures, c)
	}
	now = now.Add(maxBackoff)
	if c := try("Bearer " + testKey); c != 200 {
		t.Fatalf("after the backoff: %d", c)
	}
	// Rotation takes effect without a restart; an empty key opens nothing.
	os.WriteFile(key, []byte(strings.Repeat("z", 43)), 0o600)
	if c := try("Bearer " + testKey); c != 401 {
		t.Fatalf("old key after rotation: %d", c)
	}
	os.WriteFile(key, nil, 0o600)
	if c := try("Bearer "); c != 401 {
		t.Fatalf("empty key: %d", c)
	}
}

func TestParseRef(t *testing.T) {
	for in, want := range map[string]imageRef{
		"php:8.5.13-fpm-trixie":                  {"docker.io", "library/php", "8.5.13-fpm-trixie"},
		"redis":                                  {"docker.io", "library/redis", "latest"},
		"getmeili/meilisearch:v1.60":             {"docker.io", "getmeili/meilisearch", "v1.60"},
		"quay.io/soketi/soketi:latest-16-alpine": {"quay.io", "soketi/soketi", "latest-16-alpine"},
		"localhost:5000/x:1@sha256:abc":          {"localhost:5000", "x", "1"},
	} {
		if got := parseRef(in); got != want {
			t.Errorf("parseRef(%q) = %+v", in, got)
		}
	}
}

func TestVersionUpdates(t *testing.T) {
	type want struct{ sev, avail, key, value string }
	for _, c := range []struct {
		image string
		tags  []string
		want  []want
	}{
		{"php:8.5.13-fpm-trixie",
			[]string{"8.5.14-fpm-trixie", "8.5.15-fpm-alpine", "8.5.14", "8.5.2-fpm-trixie", "8.6.0-fpm-trixie", "8.6.0RC1-fpm-trixie", "9.0.0-fpm-trixie", "8.5-fpm-trixie"},
			[]want{{"patch", "8.5.14", "PHP_VERSION", "8.5.14"}, {"info", "8.6.0", "", ""}, {"info", "9.0.0", "", ""}}},
		{"dunglas/frankenphp:1.14.1-php8.5.13-trixie",
			[]string{"1.14.1-php8.5.14-trixie", "1.14.2-php8.5.13-trixie", "1.14.2-php8.5.14-trixie"},
			[]want{{"patch", "8.5.14", "PHP_VERSION", "8.5.14"}, {"patch", "1.14.2", "FRANKENPHP_VERSION", "1.14.2"}}},
		// Databases: never another line.
		{"postgres:18.7-alpine", []string{"18.8-alpine", "19.1-alpine", "18.10-alpine"},
			[]want{{"patch", "18.10", "POSTGRES_VERSION", "18.10"}}},
		{"mariadb:11.8.3", []string{"11.8.4", "12.1.2", "11.9.1"}, []want{{"patch", "11.8.4", "MARIADB_VERSION", "11.8.4"}}},
		{"pgvector/pgvector:0.8.7-pg18", []string{"0.8.8-pg18", "0.8.9-pg19", "0.9.0-pg18"},
			[]want{{"patch", "0.8.8", "PGVECTOR_VERSION", "0.8.8-pg18"}}},
		// Another variant than the one compose builds from POSTGRES_VERSION: no button.
		{"postgres:18.7-bookworm", []string{"18.8-bookworm"}, []want{{"patch", "18.8", "", ""}}},
		{"nginx:stable-alpine", []string{"1.30.1-alpine"}, nil},
		{"acme/custom:1.0", []string{"2.0"}, nil},
	} {
		var got []want
		for _, vc := range versionChecks(parseRef(c.image)) {
			for _, u := range versionUpdates("x", vc, c.tags) {
				w := want{u.Severity, u.Available, "", ""}
				if u.Apply != nil {
					w.key, w.value = u.Apply.Key, u.Apply.Value
				}
				got = append(got, w)
			}
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got %v\nwant %v", c.image, got, c.want)
		}
	}
	if !olderThan("3.0.0", "3.10.0") || olderThan("3.1.0", "3.1.0") {
		t.Error("olderThan")
	}
}

func TestRegistry(t *testing.T) {
	const index = "sha256:index"
	gets := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if r.URL.Query().Get("scope") != "repository:library/php:pull" {
				t.Errorf("scope %q", r.URL.Query().Get("scope"))
			}
			fmt.Fprint(w, `{"token":"T","expires_in":300}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer T" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg"`)
			w.WriteHeader(401)
			return
		}
		if r.Method == "GET" && strings.Contains(r.URL.Path, "/manifests/") {
			gets++
		}
		switch r.URL.Path {
		case "/v2/library/php/manifests/8.5":
			w.Header().Set("Docker-Content-Digest", index)
		case "/v2/library/php/manifests/" + index:
			fmt.Fprint(w, `{"manifests":[{"digest":"sha256:arm","platform":{"os":"linux","architecture":"arm64"}},{"digest":"sha256:amd","platform":{"os":"linux","architecture":"amd64"}}]}`)
		case "/v2/library/php/manifests/sha256:amd":
			fmt.Fprint(w, `{"config":{"digest":"sha256:cfg"}}`)
		case "/v2/library/php/blobs/sha256:cfg":
			fmt.Fprint(w, `{"rootfs":{"diff_ids":["a","b"]}}`)
		case "/v2/library/php/tags/list":
			if r.URL.Query().Get("last") == "" {
				w.Header().Set("Link", `</v2/library/php/tags/list?last=x&n=1000>; rel="next"`)
				fmt.Fprint(w, `{"tags":["1"]}`)
			} else {
				fmt.Fprint(w, `{"tags":["2"]}`)
			}
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	r := newRegistry("test")
	r.base = func(string) string { return srv.URL }
	ref := parseRef("php:8.5")
	if d, err := r.digest(t.Context(), ref); err != nil || d != index {
		t.Fatalf("digest %q %v", d, err)
	}
	for range 2 {
		ids, err := r.diffIDs(t.Context(), ref, "amd64")
		if err != nil || !slices.Equal(ids, []string{"a", "b"}) {
			t.Fatalf("diffIDs %v %v", ids, err)
		}
	}
	if gets != 2 {
		t.Errorf("%d manifest GETs, want 2 (cached by digest)", gets)
	}
	if tags, err := r.tags(t.Context(), ref); err != nil || !slices.Equal(tags, []string{"1", "2"}) {
		t.Fatalf("tags %v %v", tags, err)
	}
	if _, err := r.digest(t.Context(), parseRef("php:nope")); err == nil {
		t.Error("missing tag: no error")
	}
}

func TestParsers(t *testing.T) {
	apt := parseApt(`NOTE: This is only a simulation!
Inst libssl3t64 [3.5.1-1] (3.5.1-1+deb13u1 Debian-Security:13/stable-security [amd64])
Inst tzdata [2026a-0] (2026b-0 Debian:13.2/stable [all]) []
Inst new-dep (1.0 Ubuntu:24.04/noble-updates [amd64])
Conf libssl3t64 (3.5.1-1+deb13u1 Debian-Security:13/stable-security [amd64])
`)
	if len(apt) != 3 || countSecurity(apt) != 1 || !apt[0].Security || apt[1].Available != "2026b-0" || apt[2].Current != "" {
		t.Errorf("apt: %+v", apt)
	}
	apk := parseApk("(1/2) Upgrading musl (1.2.5-r0 -> 1.2.5-r1)\n(2/2) Installing x (1)\nOK: 10 MiB\n")
	if len(apk) != 1 || apk[0] != (api.Package{Name: "musl", Current: "1.2.5-r0", Available: "1.2.5-r1"}) {
		t.Errorf("apk: %+v", apk)
	}
	for in, n := range map[string]int{
		`{"advisories":[],"abandoned":[]}`:                                                0,
		`{"advisories":{"a/b":[{"title":"XSS","cve":"CVE-1","affectedVersions":"<2"}]}}`:  1,
		`{"advisories":{"a/b":{"1":{"title":"XSS","cve":null,"affectedVersions":"<2"}}}}`: 1,
	} {
		if got, err := parseComposerAudit(in); err != nil || len(got) != n {
			t.Errorf("audit %s: %v %v", in, got, err)
		}
	}
	u := composerUpdate("a/b", []advisory{{Title: "Z", Severity: "low"}, {Title: "Y", CVE: "CVE-1", Severity: "high"}, {Title: "X"}})
	if u.Title != "a/b: 3 advisories, worst high" || u.Detail != "CVE-1 Y; Z; X" {
		t.Errorf("%+v", u)
	}
	for _, c := range []struct {
		in    string
		apply bool
		n     int
	}{
		{`{"name":"laravel/framework","versions":["v12.46.0"],"latest":"v12.78.0"}`, true, 1},
		{`{"name":"laravel/framework","versions":["v12.46.0"],"latest":"v12.78.0"}`, false, 1},
		{`{"name":"laravel/framework","versions":["v12.78.0"],"latest":"v12.78.0"}`, true, 0},
		{`{"name":"laravel/framework","versions":["dev-master"],"latest":""}`, true, 0},
	} {
		got, err := parseLaravel(c.in, c.apply)
		if err != nil || len(got) != c.n || (c.n > 0 && (got[0].Title != "Laravel 12.78.0" || (got[0].Apply != nil) != c.apply)) {
			t.Errorf("laravel %s: %+v %v", c.in, got, err)
		}
	}
	for _, c := range [][3]string{
		{"php", "PHP 8.5.13 (fpm-fcgi) (built: ...)\nCopyright", "8.5.13"},
		{"mariadb", "mariadbd  Ver 11.8.3-MariaDB-ubu2404 for debian-linux-gnu on x86_64", "11.8.3"},
		{"postgres", "postgres (PostgreSQL) 18.7", "18.7"}, {"nginx", "nginx version: nginx/1.30.1", "1.30.1"},
		{"node", "v26.1.0", "26.1.0"},
	} {
		if v := parseVersion(c[0], c[1]); v != c[2] {
			t.Errorf("%s: %q", c[0], v)
		}
	}
	if total, av := parseMeminfo("MemTotal:  10 kB\nMemFree: 1 kB\nMemAvailable: 5 kB\n"); total != 10240 || av != 5120 {
		t.Error("meminfo")
	}
}

func TestDemux(t *testing.T) {
	var in, o, e bytes.Buffer
	frame := func(stream byte, s string) {
		h := [8]byte{stream}
		binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
		in.Write(h[:])
		in.WriteString(s)
	}
	frame(1, "out")
	frame(2, "err")
	frame(1, "put")
	if err := demux(&in, &o, &e); err != nil || o.String() != "output" || e.String() != "err" {
		t.Fatalf("%q %q %v", o.String(), e.String(), err)
	}
}

// newTestServer uses a fake checkout whose `dock` is the given script.
func newTestServer(t *testing.T, dock string) *Server {
	t.Helper()
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".git/dock"), 0o755)
	os.WriteFile(filepath.Join(root, "dock"), []byte("#!/bin/bash\n"+dock+"\n"), 0o755)
	key := filepath.Join(root, ".git/dock/watchdog.key")
	os.WriteFile(key, []byte(testKey), 0o600)
	s, err := New(Config{Version: "test", Project: "p", ProjectRoot: root, EnvFile: root + "/.env",
		KeyFile: key, DockerSock: root + "/none.sock", UID: os.Getuid(), GID: os.Getgid(), Direct: true})
	if err != nil {
		t.Fatal(err)
	}
	s.jobs.onDone = nil // no network in tests
	return s
}

func TestResolve(t *testing.T) {
	s := newTestServer(t, "")
	for _, r := range []api.JobRequest{
		{Action: ""}, {Action: "sh"}, {Action: "deploy", Key: "X"},
		{Action: "set-version"}, {Action: "set-version", Key: "PHP_VERSION"},
		{Action: "set-version", Key: "DB_PASSWORD", Value: "1"}, {Action: "set-version", Key: "PHP_VERSION", Value: "8.5 ; id"},
		{Action: "set-version", Key: "PHP_VERSION", Value: "$(id)"}, {Action: "set-version", Key: "PHP_VERSION", Value: "-y"},
		{Action: "set-version", Key: "PHP_VERSION", Value: "8.5\n"}, {Action: "set-version", Key: "PHP_VERSION", Value: "a/b"},
		{Action: "composer-fix"},                                                 // not in this project's dock
		{Action: "host-upgrade"}, {Action: "host-reboot", Confirm: s.hostname()}, // direct mode
	} {
		if _, _, err := s.resolve(r); !errors.Is(err, errBadJob) {
			t.Errorf("%+v accepted (%v)", r, err)
		}
	}
	argv, root, err := s.resolve(api.JobRequest{Action: "set-version", Key: "PHP_VERSION", Value: "8.5.14"})
	if err != nil || root || !slices.Equal(argv[len(argv)-4:], []string{"patch", "-y", "--set", "PHP_VERSION=8.5.14"}) {
		t.Errorf("%v %v %v", argv, root, err)
	}
	s.exec = hostActionsExec{directExec{}}
	os.MkdirAll(s.cfg.ProjectRoot+"/scripts/lib", 0o755)
	os.WriteFile(s.cfg.ProjectRoot+"/scripts/lib/composer-fix.sh", []byte("#\n"), 0o600)
	if argv, root, err := s.resolve(api.JobRequest{Action: "composer-fix"}); err != nil || root || !slices.Equal(argv[len(argv)-2:], []string{"composer-fix", "-y"}) {
		t.Errorf("composer-fix: %v %v %v", argv, root, err)
	}
	if !slices.Contains(s.info().Capabilities, api.ActionComposerFix) {
		t.Error("composer-fix missing from the capabilities")
	}
	if _, _, err := s.resolve(api.JobRequest{Action: "laravel-update"}); !errors.Is(err, errBadJob) {
		t.Errorf("laravel-update accepted with an old dock: %v", err)
	}
	os.WriteFile(s.cfg.ProjectRoot+"/scripts/lib/composer-fix.sh", []byte("case x in\n--laravel) ;;\nesac\n"), 0o600)
	if argv, root, err := s.resolve(api.JobRequest{Action: "laravel-update"}); err != nil || root || !slices.Equal(argv[len(argv)-3:], []string{"composer-fix", "--laravel", "-y"}) {
		t.Errorf("laravel-update: %v %v %v", argv, root, err)
	}
	if _, _, err := s.resolve(api.JobRequest{Action: "host-reboot"}); err == nil {
		t.Error("reboot without confirmation accepted")
	}
	if _, root, err := s.resolve(api.JobRequest{Action: "host-reboot", Confirm: s.hostname()}); err != nil || !root {
		t.Errorf("confirmed reboot: %v", err)
	}
}

func TestLaravelNext(t *testing.T) {
	for _, c := range []struct {
		merge          bool
		merged, action string
	}{
		{false, "12.78.0", "laravel-update"}, {true, "", "laravel-update"}, {true, "12.46.0", "laravel-update"},
		{true, "12.77.0", "laravel-update"}, {true, "junk", "laravel-update"}, {true, "12.78.0", "deploy"},
	} {
		up := api.Update{Current: "12.46.0", Available: "12.78.0", Apply: &api.JobRequest{Action: "laravel-update"}}
		if laravelNext(&up, c.merge, c.merged); up.Apply.Action != c.action {
			t.Errorf("%+v: %s", c, up.Apply.Action)
		}
	}
	up := api.Update{Current: "12.46.0", Available: "12.78.0"}
	if laravelNext(&up, true, "12.78.0"); up.Apply != nil {
		t.Error("button added where there was none")
	}
	s := newTestServer(t, "")
	os.MkdirAll(s.cfg.ProjectRoot+"/scripts/lib", 0o755)
	os.WriteFile(s.cfg.ProjectRoot+"/scripts/lib/composer-fix.sh", []byte("case x in\n--laravel) ;;\n--merge) ;;\nesac\n"), 0o600)
	if argv, root, err := s.resolve(api.JobRequest{Action: "laravel-update"}); err != nil || root || !slices.Equal(argv[len(argv)-4:], []string{"composer-fix", "--laravel", "-y", "--merge"}) {
		t.Errorf("laravel-update: %v %v %v", argv, root, err)
	}
}

func TestUpdateAll(t *testing.T) {
	s := newTestServer(t, `VERSION="3.3.0"`)
	args := func() ([]string, error) {
		argv, root, err := s.resolve(api.JobRequest{Action: "update"})
		if err != nil {
			return nil, err
		}
		if i := slices.Index(argv, "patch"); i >= 0 && !root {
			return argv[i:], nil
		}
		return argv, errors.New("not a patch")
	}
	set := func(k, v string) api.Update {
		return api.Update{Apply: &api.JobRequest{Action: api.ActionSetVersion, Key: k, Value: v}}
	}
	if a, err := args(); err != nil || !slices.Equal(a, []string{"patch", "-y"}) {
		t.Errorf("nothing pending: %v %v", a, err)
	}
	s.updates.last.Items = []api.Update{{Title: "note"}, {Apply: &api.JobRequest{Action: api.ActionPatch}}, set("PHP_VERSION", "8.5.14")}
	if a, err := args(); err != nil || !slices.Equal(a, []string{"patch", "-y", "--set", "PHP_VERSION=8.5.14"}) {
		t.Errorf("one: %v %v", a, err)
	}
	s.updates.last.Items = append(s.updates.last.Items, set("REDIS_VERSION", "8.2-alpine"), set("PHP_VERSION", "8.5.15"))
	if _, err := args(); !errors.Is(err, errBadJob) {
		t.Errorf("two with an old dock: %v", err)
	}
	os.WriteFile(filepath.Join(s.cfg.ProjectRoot, "dock"), []byte("VERSION=\"3.4.0\"\n"), 0o755)
	if a, err := args(); err != nil || !slices.Equal(a, []string{"patch", "-y", "--set", "PHP_VERSION=8.5.14", "--set", "REDIS_VERSION=8.2-alpine"}) {
		t.Errorf("two: %v %v", a, err)
	}
}

func TestJobStep(t *testing.T) {
	s := newTestServer(t, "")
	if err := s.jobs.init(); err != nil {
		t.Fatal(err)
	}
	j := api.Job{ID: "20260101-000000-abcdef", Status: api.JobRunning}
	log := func(text string) { os.WriteFile(s.jobs.file(j.ID, ".log"), []byte(text), 0o600) }
	if got := s.jobs.withStep(j).Step; got != "" {
		t.Errorf("no log: %q", got)
	}
	log("▸ [1/9] Preparing host\nx\n✓ [1/9] Preparing host 0s\n▸ [3/9] Building image a:b\n" + strings.Repeat("noise ▸ [9/9] no\n", 5000))
	if got := s.jobs.withStep(j).Step; got != "[3/9] Building image a:b" {
		t.Errorf("step: %q", got)
	}
	j.Status = api.JobOK
	if got := s.jobs.withStep(j).Step; got != "" {
		t.Errorf("finished: %q", got)
	}
}

func TestScheduledReboot(t *testing.T) {
	s := newTestServer(t, "")
	s.exec = hostActionsExec{directExec{}}
	in := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	for _, r := range []api.JobRequest{
		{Action: "host-reboot-schedule"}, {Action: "host-reboot-schedule", At: "03:00"},
		{Action: "host-reboot-schedule", At: in(-time.Hour)}, {Action: "host-reboot-schedule", At: in(25 * time.Hour)},
		{Action: "host-upgrade", At: "$(id)"}, {Action: "deploy", At: in(time.Hour)}, {Action: "host-reboot-cancel", At: in(time.Hour)},
	} {
		if _, _, err := s.resolve(r); !errors.Is(err, errBadJob) {
			t.Errorf("%+v accepted (%v)", r, err)
		}
	}
	at := time.Now().Add(5 * time.Hour).Truncate(time.Second)
	for _, action := range []string{"host-upgrade", "host-reboot-schedule"} {
		argv, root, err := s.resolve(api.JobRequest{Action: action, At: at.Format(time.RFC3339)})
		if err != nil || !root || argv[len(argv)-1] != fmt.Sprint(at.Unix()) {
			t.Errorf("%s: %v %v %v", action, argv, root, err)
		}
	}
	if argv, _, err := s.resolve(api.JobRequest{Action: "host-upgrade"}); err != nil || argv[len(argv)-1] != "" {
		t.Errorf("upgrade without reboot: %v %v", argv, err)
	}
	if got := parseShutdown("USEC=1766458800000000\nWARN_WALL=1\nMODE=reboot\n"); got == nil || got.Unix() != 1766458800 {
		t.Errorf("scheduled: %v", got)
	}
	for _, in := range []string{"", "USEC=1766458800000000\nMODE=poweroff\n", "MODE=reboot\n"} {
		if got := parseShutdown(in); got != nil {
			t.Errorf("%q: %v", in, got)
		}
	}
}

type hostActionsExec struct{ directExec }

func (hostActionsExec) hostActions() bool { return true }

func TestUnitArgs(t *testing.T) {
	n := nsExec{"/srv/app", 1001, 1002}
	u := strings.Join(n.unit(jobSpec{id: "x", argv: []string{"/srv/app/dock"}, log: "/l", exit: "/e"}), " ")
	for _, want := range []string{"--uid=1001", "--gid=1002", "--unit=dock-job-x", "append:/l", "WorkingDirectory=/srv/app"} {
		if !strings.Contains(u, want) {
			t.Errorf("missing %s in %s", want, u)
		}
	}
	if strings.Contains(strings.Join(n.unit(jobSpec{id: "x", root: true}), " "), "--uid") {
		t.Error("host jobs must run as root")
	}
}

func waitJob(t *testing.T, s *Server, id string) api.Job {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	j, err := s.jobs.stream(ctx, id, 0, func(api.LogEvent) error { return nil }, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestJobLifecycle(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "gate")
	s := newTestServer(t, `echo "args: $*"; until [ -f '`+gate+`' ]; do sleep 0.05; done; echo "è finito"; exit 3`)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	call := func(method, path, body string) (int, []byte) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testKey)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var b bytes.Buffer
		b.ReadFrom(res.Body)
		return res.StatusCode, b.Bytes()
	}

	if c, b := call("POST", "/v1/jobs", `{"action":"patch","cmd":"id"}`); c != 400 {
		t.Errorf("unknown field: %d %s", c, b)
	}
	code, b := call("POST", "/v1/jobs", `{"action":"patch"}`)
	var j api.Job
	if json.Unmarshal(b, &j); code != 202 || j.Status != api.JobRunning {
		t.Fatalf("%d %s", code, b)
	}
	if c, b := call("POST", "/v1/jobs", `{"action":"restart"}`); c != 409 {
		t.Errorf("second job: %d %s", c, b)
	}

	// Another watchdog on the same checkout picks the running job up.
	s2, err := New(s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	s2.jobs.onDone = nil
	os.WriteFile(gate, nil, 0o600)
	done := waitJob(t, s, j.ID)
	if done.Status != api.JobFailed || done.ExitCode == nil || *done.ExitCode != 3 || done.FinishedAt == nil {
		t.Fatalf("%+v", done)
	}
	if got := waitJob(t, s2, j.ID); got.Status != api.JobFailed {
		t.Errorf("after a restart: %+v", got)
	}

	_, b = call("GET", "/v1/jobs/"+j.ID+"/stream", "")
	if !strings.Contains(string(b), "args: -v -e "+s.cfg.EnvFile+" patch -y") || !strings.Contains(string(b), "è finito") || !strings.Contains(string(b), "event: end") {
		t.Errorf("stream: %s", b)
	}
	if _, b = call("GET", "/v1/jobs/"+j.ID+"/stream?offset=5", ""); !strings.Contains(string(b), `"text":" -v`) {
		t.Errorf("resumed stream: %s", b)
	}
	for _, id := range []string{"..%2f..%2fwatchdog", "20260101-000000-abcdef"} {
		if c, _ := call("GET", "/v1/jobs/"+id, ""); c != 404 {
			t.Errorf("job %s: %d", id, c)
		}
	}
	if c, _ := call("GET", "/v1/exec", ""); c != 501 {
		t.Errorf("/v1/exec: %d", c)
	}
	if res, err := http.Get(srv.URL + "/v1/info"); err != nil || res.StatusCode != 401 {
		t.Errorf("no key: %v %v", res.StatusCode, err)
	}
}

func TestLostJob(t *testing.T) {
	s := newTestServer(t, "kill -9 $PPID; kill -9 $$")
	j, err := s.jobs.start(api.JobRequest{Action: api.ActionRestart})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, s, j.ID); got.Status != api.JobLost {
		t.Errorf("%+v", got)
	}
}

func TestGitInfo(t *testing.T) {
	s := newTestServer(t, `VERSION="3.1.0"`)
	root := s.cfg.ProjectRoot
	os.WriteFile(root+"/.git/HEAD", []byte("ref: refs/heads/feature/x\n"), 0o600)
	os.WriteFile(root+"/.git/packed-refs", []byte("# pack-refs\nabc123 refs/heads/feature/x\n"), 0o600)
	os.WriteFile(root+"/.git/dock/autodeploy-last", []byte("ok abc123 2026-01-01T00:00:00Z manual\n"), 0o600)
	in := s.info()
	if in.Git != (api.Git{Branch: "feature/x", Head: "abc123"}) || in.DockVersion != "3.1.0" || in.LastDeploy.Detail != "manual" {
		t.Errorf("%+v", in)
	}
}

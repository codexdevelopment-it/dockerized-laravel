package watchdog

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/api"
)

const keepJobs = 50

var (
	jobIDRe        = regexp.MustCompile(`^\d{8}-\d{6}-[0-9a-f]{6}$`)
	versionValueRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	errBusy        = errors.New("another job is running for this project")
	errBadJob      = errors.New("invalid job")
)

// versionKeys that set-version accepts. dock has the same list and also
// refuses values outside the current release line.
var versionKeys = []string{
	"PHP_VERSION", "NODE_VERSION", "FRANKENPHP_VERSION", "MARIADB_VERSION", "POSTGRES_VERSION",
	"PGVECTOR_VERSION", "NGINX_VERSION", "CADDY_VERSION", "REDIS_VERSION", "MAILPIT_VERSION",
	"MEILISEARCH_VERSION", "PHPMYADMIN_VERSION", "SOKETI_VERSION", "GOTENBERG_VERSION", "WATCHDOG_VERSION",
}

// hostUpgrade: -w so two watchdogs of the same droplet queue up; confold keeps
// edited config files without asking.
const hostUpgrade = `set -e
export DEBIAN_FRONTEND=noninteractive
apt-get -o DPkg::Lock::Timeout=600 update
apt-get -o DPkg::Lock::Timeout=600 -y -o Dpkg::Use-Pty=0 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold upgrade
[ -n "$1" ] || exit 0
if [ -e /run/reboot-required ]; then ` + scheduleReboot + `; else echo "No reboot needed"; fi`

// $1 is a Unix time: shutdown wants the host's own clock. A second call
// replaces the first; systemd keeps it in /run, so a reboot clears it.
const scheduleReboot = `shutdown -r "$(date -d "@$1" +%H:%M)"`

// rebootTime turns At into the Unix time for scheduleReboot.
func rebootTime(at string) (string, error) {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return "", errors.New("at must be an RFC 3339 time")
	}
	if d := time.Until(t); d < time.Minute || d >= 24*time.Hour {
		return "", errors.New("at must be within the next 24 hours")
	}
	return strconv.FormatInt(t.Unix(), 10), nil
}

// resolve turns a request into a fixed argv.
func (s *Server) resolve(r api.JobRequest) (argv []string, root bool, err error) {
	bad := func(f string, a ...any) ([]string, bool, error) {
		return nil, false, fmt.Errorf("%w: "+f, append([]any{errBadJob}, a...)...)
	}
	if (r.Key != "" || r.Value != "") && r.Action != api.ActionSetVersion {
		return bad("%s takes no key/value", r.Action)
	}
	if r.At != "" && r.Action != api.ActionHostUpgrade && r.Action != api.ActionHostRebootSchedule {
		return bad("%s takes no time", r.Action)
	}
	dock := []string{filepath.Join(s.cfg.ProjectRoot, "dock"), "-v", "-e", s.cfg.EnvFile}
	lock := []string{"flock", "-w", "1800", "/run/lock/dock-host.lock"}
	switch r.Action {
	case api.ActionDeploy:
		return append(dock, "deploy", "-y"), false, nil
	case api.ActionPatch:
		return append(dock, "patch", "-y"), false, nil
	case api.ActionUpdate:
		argv = append(dock, "patch", "-y")
		sets := s.updates.versions()
		if len(sets) > 1 && olderThan(s.dockVersion(), "3.4.0") {
			return bad("the project's dock is too old to update several images at once: ./dock update")
		}
		for _, v := range sets {
			argv = append(argv, "--set", v)
		}
		return argv, false, nil
	case api.ActionComposerFix:
		if !s.hasComposerFix() {
			return bad("the project's dock is too old: ./dock update")
		}
		return append(dock, "composer-fix", "-y"), false, nil
	case api.ActionLaravelUpdate:
		if !s.hasLaravelUpdate() {
			return bad("the project's dock is too old: ./dock update")
		}
		argv = append(dock, "composer-fix", "--laravel", "-y")
		if s.hasLaravelMerge() {
			argv = append(argv, "--merge")
		}
		return argv, false, nil
	case api.ActionRestart:
		return append(dock, "restart"), false, nil
	case api.ActionSetVersion:
		if !slices.Contains(versionKeys, r.Key) {
			return bad("unknown version key %q", r.Key)
		}
		if !versionValueRe.MatchString(r.Value) {
			return bad("value is not an image version")
		}
		return append(dock, "patch", "-y", "--set", r.Key+"="+r.Value), false, nil
	case api.ActionHostUpgrade, api.ActionHostReboot, api.ActionHostRebootSchedule, api.ActionHostRebootCancel:
		if !s.exec.hostActions() {
			return bad("%s is not available on this host", r.Action)
		}
		if r.Action == api.ActionHostRebootCancel {
			return []string{"shutdown", "-c"}, true, nil
		}
		at := ""
		if r.At != "" || r.Action == api.ActionHostRebootSchedule {
			if at, err = rebootTime(r.At); err != nil {
				return bad("%v", err)
			}
		}
		switch r.Action {
		case api.ActionHostUpgrade:
			return append(lock, "/bin/bash", "-c", hostUpgrade, "host-upgrade", at), true, nil
		case api.ActionHostRebootSchedule:
			return []string{"/bin/bash", "-c", scheduleReboot, "reboot", at}, true, nil
		}
		if r.Confirm == "" || r.Confirm != s.hostname() {
			return bad("confirm must repeat the hostname")
		}
		return append(lock, "systemctl", "reboot"), true, nil
	}
	return bad("unknown action %q", r.Action)
}

// jobStore keeps <id>.json, <id>.log and <id>.exit in .git/dock/watchdog/jobs
// on the host, so jobs outlive the watchdog.
type jobStore struct {
	s        *Server
	hostDir  string
	dir      string
	uid, gid int
	mu       sync.Mutex
	onDone   func(api.Job)
}

func (js *jobStore) file(id, ext string) string { return filepath.Join(js.dir, id+ext) }

func (js *jobStore) init() error {
	if err := os.MkdirAll(js.dir, 0o700); err != nil {
		return err
	}
	// The job runs as the owner of the checkout and writes here.
	js.chown(filepath.Dir(js.dir))
	js.chown(js.dir)
	return nil
}

func (js *jobStore) chown(p string) {
	if os.Geteuid() == 0 {
		if err := os.Lchown(p, js.uid, js.gid); err != nil {
			log.Printf("chown %s: %v", p, err)
		}
	}
}

func (js *jobStore) save(j api.Job) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	// A name of its own: while a deploy replaces the watchdog, the old one and
	// the new one can both save the end of the job.
	f, err := os.CreateTemp(js.dir, j.ID+".json.*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // nothing left to remove once renamed
	_, err = f.Write(b)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	js.chown(f.Name())
	return os.Rename(f.Name(), js.file(j.ID, ".json"))
}

func (js *jobStore) get(id string) (api.Job, error) {
	var j api.Job
	if !jobIDRe.MatchString(id) {
		return j, os.ErrNotExist
	}
	b, err := os.ReadFile(js.file(id, ".json"))
	if err != nil {
		return j, err
	}
	return j, json.Unmarshal(b, &j)
}

// list returns the stored jobs, newest first.
func (js *jobStore) list() []api.Job {
	names, _ := filepath.Glob(filepath.Join(js.dir, "*.json"))
	slices.Sort(names)
	slices.Reverse(names)
	jobs := []api.Job{}
	for _, n := range names {
		if j, err := js.get(strings.TrimSuffix(filepath.Base(n), ".json")); err == nil {
			jobs = append(jobs, j)
		}
	}
	return jobs
}

var stepRe = regexp.MustCompile(`(?m)^▸ (\[\d+/\d+\] .+)$`)

// withStep adds what a running job is doing: the last step dock announced.
func (js *jobStore) withStep(j api.Job) api.Job {
	if j.Status == api.JobRunning {
		b, _ := os.ReadFile(js.file(j.ID, ".log"))
		if i := bytes.LastIndex(b, []byte("\n▸ ")); i >= 0 {
			b = b[i+1:]
		}
		if m := stepRe.FindSubmatch(b); m != nil {
			j.Step = string(m[1])
		}
	}
	return j
}

func (js *jobStore) start(r api.JobRequest) (api.Job, error) {
	if err := js.s.exec.supported(); err != nil {
		return api.Job{}, fmt.Errorf("%w: %v", errBadJob, err)
	}
	argv, root, err := js.s.resolve(r)
	if err != nil {
		return api.Job{}, err
	}
	js.mu.Lock()
	defer js.mu.Unlock()
	if err := js.init(); err != nil {
		return api.Job{}, err
	}
	jobs := js.list()
	if slices.ContainsFunc(jobs, func(j api.Job) bool { return j.Status == api.JobRunning }) {
		return api.Job{}, errBusy
	}
	for i, j := range jobs {
		if i >= keepJobs-1 {
			for _, ext := range []string{".json", ".log", ".exit"} {
				os.Remove(js.file(j.ID, ext))
			}
		}
	}

	now := time.Now().UTC()
	rnd := make([]byte, 3)
	rand.Read(rnd)
	j := api.Job{ID: fmt.Sprintf("%s-%x", now.Format("20060102-150405"), rnd), Action: r.Action,
		Key: r.Key, Value: r.Value, Status: api.JobRunning, StartedAt: now}
	if err := os.WriteFile(js.file(j.ID, ".log"), nil, 0o600); err != nil {
		return api.Job{}, err
	}
	js.chown(js.file(j.ID, ".log"))
	// Saved before starting: a job must never run without a record.
	if err := js.save(j); err != nil {
		return api.Job{}, err
	}
	j.PID, err = js.s.exec.start(jobSpec{id: j.ID, argv: argv, root: root,
		log: filepath.Join(js.hostDir, j.ID+".log"), exit: filepath.Join(js.hostDir, j.ID+".exit")})
	if err != nil {
		os.WriteFile(js.file(j.ID, ".log"), []byte(err.Error()+"\n"), 0o600)
		js.finish(&j, api.JobFailed, nil)
		return j, err
	}
	if err := js.save(j); err != nil {
		log.Printf("job %s: %v", j.ID, err)
	}
	log.Printf("job %s started: %s %s", j.ID, j.Action, strings.TrimSpace(j.Key+" "+j.Value))
	go js.watch(j)
	return j, nil
}

func (js *jobStore) finish(j *api.Job, status string, code *int) {
	now := time.Now().UTC()
	j.Status, j.ExitCode, j.FinishedAt, j.PID = status, code, &now, 0
	if err := js.save(*j); err != nil {
		log.Printf("job %s: %v", j.ID, err)
	}
	log.Printf("job %s: %s", j.ID, status)
}

// exitCode reads what the wrapper wrote, if the job ended.
func (js *jobStore) exitCode(id string) (int, bool) {
	b, err := os.ReadFile(js.file(id, ".exit"))
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return n, err == nil
}

// watch follows a job to its end, started now or by a previous watchdog.
func (js *jobStore) watch(j api.Job) {
	for tick := 1; ; tick++ {
		code, done := js.exitCode(j.ID)
		if !done && tick%5 == 0 && !js.s.exec.alive(j.ID, j.PID) {
			// It may have ended between the two checks.
			if code, done = js.exitCode(j.ID); !done {
				status := api.JobLost
				if j.Action == api.ActionHostReboot {
					status = api.JobOK
				}
				js.finish(&j, status, nil)
				break
			}
		}
		if done {
			status := api.JobOK
			if code != 0 {
				status = api.JobFailed
			}
			js.finish(&j, status, &code)
			break
		}
		time.Sleep(time.Second)
	}
	if js.onDone != nil {
		js.onDone(j)
	}
}

// resume picks up the jobs left running by a previous watchdog.
func (js *jobStore) resume() {
	for _, j := range js.list() {
		if j.Status == api.JobRunning {
			log.Printf("job %s: still running, following it", j.ID)
			go js.watch(j)
		}
	}
}

// stream sends the log from offset, then follows it until the job ends. Only
// whole lines are sent while it runs, so offsets never split a character.
func (js *jobStore) stream(ctx context.Context, id string, offset int64, send func(api.LogEvent) error, ping func() error) (api.Job, error) {
	j, err := js.get(id)
	if err != nil {
		return j, err
	}
	f, err := os.Open(js.file(id, ".log"))
	if err != nil {
		return j, err
	}
	defer f.Close()
	buf := make([]byte, 64<<10)
	for idle := 0; ; {
		// Status first: output written before the end is then never missed.
		if j, err = js.get(id); err != nil {
			return j, err
		}
		for {
			n, err := f.ReadAt(buf, offset)
			if n == 0 {
				break
			}
			chunk := buf[:n]
			if i := strings.LastIndexByte(string(chunk), '\n'); i >= 0 {
				chunk = chunk[:i+1]
			} else if n < len(buf) && j.Status == api.JobRunning {
				break
			}
			offset += int64(len(chunk))
			idle = 0
			if err := send(api.LogEvent{Text: strings.ToValidUTF8(string(chunk), "\uFFFD"), Offset: offset}); err != nil {
				return j, err
			}
			if err != nil && err != io.EOF {
				return j, err
			}
		}
		if j.Status != api.JobRunning {
			return j, nil
		}
		if idle++; idle%30 == 0 {
			if err := ping(); err != nil {
				return j, err
			}
		}
		select {
		case <-ctx.Done():
			return j, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

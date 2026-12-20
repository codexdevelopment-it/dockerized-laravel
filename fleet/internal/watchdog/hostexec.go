package watchdog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// hostPath is the PATH of everything run on the host (docker may be a snap).
const hostPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/snap/bin"

// jobSpec is a resolved job: a fixed argv, never a shell string from outside.
type jobSpec struct {
	id   string
	argv []string
	root bool
	log  string // host paths
	exit string
}

// jobWrapper records the exit code next to the log: the watchdog may be
// recreated by the very job it started.
const jobWrapper = `out=$1; shift
[ -n "${HOME:-}" ] || HOME=$(getent passwd "$(id -u)" 2>/dev/null | cut -d: -f6)
export HOME
"$@"; rc=$?
printf '%s\n' "$rc" > "$out.tmp" && mv "$out.tmp" "$out"
exit "$rc"`

// executor runs things on the host.
type executor interface {
	// path maps a host path to one this process can open.
	path(string) string
	// output runs a short read-only command.
	output(ctx context.Context, argv ...string) (string, error)
	start(j jobSpec) (pid int, err error)
	alive(id string, pid int) bool
	// supported says why jobs can't run, or nil.
	supported() error
	// hostActions: apt upgrade and reboot are allowed.
	hostActions() bool
}

// nsExec enters the host's namespaces (needs pid: host + privileged) and runs
// jobs as transient systemd units: outside the container's cgroup, they
// survive when a deploy replaces this container.
type nsExec struct {
	root     string // checkout
	uid, gid int
}

func (n nsExec) path(p string) string { return filepath.Join("/proc/1/root", p) }

func (n nsExec) command(ctx context.Context, argv ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, "nsenter", append([]string{"-t", "1", "-m", "-u", "-i", "-n", "-p", "--"}, argv...)...)
	c.Env = []string{"PATH=" + hostPath, "LC_ALL=C"}
	c.WaitDelay = time.Second
	return c
}

func (n nsExec) output(ctx context.Context, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := n.command(ctx, argv...).Output()
	return string(out), err
}

func (n nsExec) supported() error {
	if _, err := os.Stat(n.path("/run/systemd/system")); err != nil {
		return errors.New("the host doesn't run systemd: jobs are disabled")
	}
	return nil
}

func (n nsExec) hostActions() bool {
	_, err := os.Stat(n.path("/usr/bin/apt-get"))
	return err == nil && n.supported() == nil
}

func (n nsExec) unit(j jobSpec) []string {
	args := []string{"systemd-run", "--quiet", "--collect", "--service-type=exec",
		"--unit=dock-job-" + j.id,
		"--property=StandardOutput=append:" + j.log,
		"--property=StandardError=append:" + j.log,
		// Like a shell: what post-deploy.sh leaves in background keeps running.
		"--property=KillMode=process",
		"--setenv=PATH=" + hostPath, "--setenv=NO_COLOR=1", "--setenv=TERM=dumb"}
	if !j.root {
		args = append(args, fmt.Sprintf("--uid=%d", n.uid), fmt.Sprintf("--gid=%d", n.gid),
			"--property=WorkingDirectory="+n.root)
	}
	return append(append(args, "/bin/bash", "-c", jobWrapper, "dock-job", j.exit), j.argv...)
}

func (n nsExec) start(j jobSpec) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := n.command(ctx, n.unit(j)...).CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("systemd-run: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return 0, nil
}

func (n nsExec) alive(id string, _ int) bool {
	out, err := n.output(context.Background(), "systemctl", "show", "--property=ActiveState", "--value", "dock-job-"+id+".service")
	if err != nil {
		return true // can't tell: keep it running
	}
	switch strings.TrimSpace(out) {
	case "inactive", "failed":
		return false
	}
	return true
}

// directExec runs jobs as child processes of this one, without nsenter. Tests
// and local trials only: main allows it on loopback alone, and it never offers
// the host actions.
type directExec struct{ root string }

func (d directExec) path(p string) string { return p }
func (d directExec) supported() error     { return nil }
func (d directExec) hostActions() bool    { return false }

func (d directExec) output(ctx context.Context, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
	return string(out), err
}

func (d directExec) start(j jobSpec) (int, error) {
	if j.root {
		return 0, errors.New("host actions are disabled with --exec=direct")
	}
	f, err := os.OpenFile(j.log, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	c := exec.Command("/bin/bash", append([]string{"-c", jobWrapper, "dock-job", j.exit}, j.argv...)...)
	c.Dir, c.Stdout, c.Stderr = d.root, f, f
	c.Env = append(os.Environ(), "NO_COLOR=1", "TERM=dumb")
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return 0, err
	}
	go c.Wait()
	return c.Process.Pid, nil
}

func (d directExec) alive(_ string, pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

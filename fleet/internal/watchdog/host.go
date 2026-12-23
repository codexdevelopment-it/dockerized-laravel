package watchdog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/api"
	"github.com/Murkrow02/dockerized-laravel/fleet/internal/tailnet"
)

// hostProbe reports on the droplet. The apt simulation takes about a second,
// so packages are cached for a few minutes.
type hostProbe struct {
	s     *Server
	mu    sync.Mutex
	at    time.Time
	pkgs  []api.Package
	tsVer string
}

func (h *hostProbe) read(p string) string {
	b, _ := os.ReadFile(h.s.exec.path(p))
	return strings.TrimSpace(string(b))
}

func (h *hostProbe) packages(ctx context.Context, fresh bool) ([]api.Package, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if fresh || time.Since(h.at) > 5*time.Minute {
		h.pkgs = []api.Package{}
		if h.s.exec.hostActions() {
			// Simulation on the host's own lists: they are refreshed by apt's
			// daily timer and by host-upgrade, never from here.
			if out, err := h.s.exec.output(ctx, "apt-get", "-s", "upgrade"); err == nil {
				h.pkgs = parseApt(out)
			}
		}
		if out, err := h.s.exec.output(ctx, "tailscale", "version"); err == nil {
			h.tsVer = strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
		}
		h.at = time.Now()
	}
	return h.pkgs, h.tsVer
}

func (h *hostProbe) invalidate() {
	h.mu.Lock()
	h.at = time.Time{}
	h.mu.Unlock()
}

var unattendedRe = regexp.MustCompile(`(?m)^\s*APT::Periodic::Unattended-Upgrade\s+"([1-9]\d*|always)"`)

func (h *hostProbe) snapshot(ctx context.Context, fresh bool) api.Host {
	out := api.Host{
		HostID: h.s.hostID(), Hostname: h.s.hostname(), OS: osName(h.read("/etc/os-release")),
		KernelRunning: h.read("/proc/sys/kernel/osrelease"), KernelInstalled: h.installedKernel(),
		Docker: h.s.docker.version(ctx), PublicIPs: publicIPs(),
	}
	out.Packages, out.Tailscale = h.packages(ctx, fresh)
	for _, p := range []string{"/var/lib/apt/periodic/update-success-stamp", "/var/lib/apt/lists"} {
		if st, err := os.Stat(h.s.exec.path(p)); err == nil {
			out.PackagesCheckedAt = st.ModTime().UTC().Format(time.RFC3339)
			break
		}
	}
	if _, err := os.Stat(h.s.exec.path("/run/reboot-required")); err == nil {
		out.RebootRequired = true
	}
	out.RebootAt = parseShutdown(h.read("/run/systemd/shutdown/scheduled"))
	confs, _ := filepath.Glob(h.s.exec.path("/etc/apt/apt.conf.d") + "/*")
	for _, c := range confs {
		if b, err := os.ReadFile(c); err == nil && unattendedRe.Match(b) {
			out.UnattendedUpgrades = true
		}
	}
	var fs syscall.Statfs_t
	if syscall.Statfs(h.s.exec.path(h.s.cfg.ProjectRoot), &fs) == nil {
		out.DiskTotal, out.DiskFree = fs.Blocks*uint64(fs.Bsize), fs.Bavail*uint64(fs.Bsize)
	}
	out.MemTotal, out.MemAvailable = parseMeminfo(h.read("/proc/meminfo"))
	out.Load1, _ = strconv.ParseFloat(firstField(h.read("/proc/loadavg")), 64)
	up, _ := strconv.ParseFloat(firstField(h.read("/proc/uptime")), 64)
	out.UptimeSeconds = int64(up)
	return out
}

// parseShutdown reads systemd's record of a scheduled shutdown (USEC=, MODE=).
func parseShutdown(s string) *time.Time {
	var at *time.Time
	reboot := false
	for line := range strings.Lines(s) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "USEC":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
				t := time.UnixMicro(n).UTC()
				at = &t
			}
		case "MODE":
			reboot = v == "reboot"
		}
	}
	if !reboot {
		return nil
	}
	return at
}

func firstField(s string) string { f, _, _ := strings.Cut(s, " "); return f }

func parseMeminfo(s string) (total, available uint64) {
	for line := range strings.Lines(s) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		n, _ := strconv.ParseUint(f[1], 10, 64)
		switch f[0] {
		case "MemTotal:":
			total = n * 1024
		case "MemAvailable:":
			available = n * 1024
		}
	}
	return
}

// installedKernel: what the next boot will run, from the vmlinuz symlink.
func (h *hostProbe) installedKernel() string {
	for _, l := range []string{"/boot/vmlinuz", "/vmlinuz"} {
		if t, err := os.Readlink(h.s.exec.path(l)); err == nil {
			if v, ok := strings.CutPrefix(filepath.Base(t), "vmlinuz-"); ok {
				return v
			}
		}
	}
	return ""
}

// publicIPs of the host's interfaces (the watchdog shares its network
// namespace). The panel probes them to prove the port is closed from outside.
func publicIPs() []string {
	ips := []string{}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && tailnet.Public(p.Addr()) {
			ips = append(ips, p.Addr().Unmap().String())
		}
	}
	slices.Sort(ips)
	return slices.Compact(ips)
}

func (s *Server) hostname() string {
	if _, direct := s.exec.(directExec); !direct {
		if h := s.host.read("/proc/sys/kernel/hostname"); h != "" {
			return h
		}
	}
	h, _ := os.Hostname()
	return h
}

// hostID groups the apps of one droplet. machine-id is confidential: hash it.
func (s *Server) hostID() string {
	id := s.host.read("/etc/machine-id")
	if id == "" {
		id = s.hostname()
	}
	sum := sha256.Sum256([]byte("dock-watchdog:" + id))
	return hex.EncodeToString(sum[:8])
}

// Package api holds the JSON types shared by the watchdog and the panel.
package api

import "time"

// Actions a watchdog can run. The list is closed on purpose: there is no
// endpoint that takes a free-form command.
const (
	ActionDeploy     = "deploy"
	ActionPatch      = "patch"
	ActionRestart    = "restart"
	ActionSetVersion = "set-version"
	// ActionUpdate is patch plus every pending set-version, in one build.
	ActionUpdate = "update"
	// ActionComposerFix pushes a branch with a new composer.lock; the app stays.
	ActionComposerFix = "composer-fix"
	// ActionLaravelUpdate does the same for Laravel only, minor versions.
	ActionLaravelUpdate = "laravel-update"
	// CapLaravelMerge is a capability: laravel-update merges into the branch.
	CapLaravelMerge   = "laravel-merge"
	ActionHostUpgrade = "host-upgrade"
	ActionHostReboot  = "host-reboot"
	// Reboot later, at JobRequest.At, and take that back.
	ActionHostRebootSchedule = "host-reboot-schedule"
	ActionHostRebootCancel   = "host-reboot-cancel"
)

// Job states.
const (
	JobRunning = "running"
	JobOK      = "ok"
	JobFailed  = "failed"
	// JobLost: the unit is gone and left no exit code (host crash, kill).
	JobLost = "lost"
)

// Update kinds and severities.
const (
	KindImage    = "image"    // the tag points to a newer image
	KindVersion  = "version"  // a newer tag exists
	KindPackages = "packages" // OS packages inside a container
	KindComposer = "composer" // composer audit
	KindLaravel  = "laravel"  // newer laravel/framework, same major
	KindToolkit  = "toolkit"  // dock itself
	KindHost     = "host"     // apt packages of the host
	KindReboot   = "reboot"   // host waiting for a reboot
	SevSecurity  = "security" // fixes known vulnerabilities
	SevPatch     = "patch"    // same release line, safe to apply
	SevInfo      = "info"     // report only
)

type Info struct {
	WatchdogVersion string      `json:"watchdog_version"`
	DockVersion     string      `json:"dock_version"`
	Project         string      `json:"project"`
	Env             string      `json:"env"`
	Server          string      `json:"server"`
	DBDriver        string      `json:"db_driver"`
	HostID          string      `json:"host_id"`
	Hostname        string      `json:"hostname"`
	Port            int         `json:"port"`
	Git             Git         `json:"git"`
	LastDeploy      *LastDeploy `json:"last_deploy,omitempty"`
	Capabilities    []string    `json:"capabilities"`
	Time            time.Time   `json:"time"`
}

type Git struct {
	Branch string `json:"branch"`
	Head   string `json:"head"`
}

type LastDeploy struct {
	Status string `json:"status"`
	Commit string `json:"commit"`
	At     string `json:"at"`
	Detail string `json:"detail,omitempty"`
}

type Stack struct {
	Containers []Container `json:"containers"`
}

type Container struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Service   string            `json:"service"`
	Image     string            `json:"image"`
	BaseImage string            `json:"base_image,omitempty"`
	Digest    string            `json:"digest,omitempty"`
	Created   string            `json:"image_created,omitempty"`
	State     string            `json:"state"`
	Health    string            `json:"health,omitempty"`
	StartedAt string            `json:"started_at,omitempty"`
	Versions  map[string]string `json:"versions"`
}

type Package struct {
	Name      string `json:"name"`
	Current   string `json:"current,omitempty"`
	Available string `json:"available,omitempty"`
	Security  bool   `json:"security,omitempty"`
}

type Update struct {
	Kind      string      `json:"kind"`
	Severity  string      `json:"severity"`
	Service   string      `json:"service,omitempty"`
	Title     string      `json:"title"`
	Detail    string      `json:"detail,omitempty"`
	Current   string      `json:"current,omitempty"`
	Available string      `json:"available,omitempty"`
	Packages  []Package   `json:"packages,omitempty"`
	Apply     *JobRequest `json:"apply,omitempty"`
}

type Updates struct {
	CheckedAt  time.Time `json:"checked_at"`
	Refreshing bool      `json:"refreshing"`
	Items      []Update  `json:"items"`
	Errors     []string  `json:"errors,omitempty"`
}

type Host struct {
	HostID             string     `json:"host_id"`
	Hostname           string     `json:"hostname"`
	OS                 string     `json:"os"`
	KernelRunning      string     `json:"kernel_running"`
	KernelInstalled    string     `json:"kernel_installed,omitempty"`
	Docker             string     `json:"docker"`
	Tailscale          string     `json:"tailscale,omitempty"`
	Packages           []Package  `json:"packages"`
	PackagesCheckedAt  string     `json:"packages_checked_at,omitempty"`
	RebootRequired     bool       `json:"reboot_required"`
	RebootAt           *time.Time `json:"reboot_at,omitempty"`
	UnattendedUpgrades bool       `json:"unattended_upgrades"`
	DiskTotal          uint64     `json:"disk_total"`
	DiskFree           uint64     `json:"disk_free"`
	MemTotal           uint64     `json:"mem_total"`
	MemAvailable       uint64     `json:"mem_available"`
	Load1              float64    `json:"load1"`
	UptimeSeconds      int64      `json:"uptime_seconds"`
	PublicIPs          []string   `json:"public_ips"`
}

type JobRequest struct {
	Action string `json:"action"`
	// set-version
	Key   string `json:"key,omitempty"`
	Value string `json:"value,omitempty"`
	// host-reboot-schedule: when, RFC 3339, within 24 hours. host-upgrade: the
	// same, only if the upgrade leaves the host waiting for a reboot.
	At string `json:"at,omitempty"`
	// host-reboot: must repeat the hostname
	Confirm string `json:"confirm,omitempty"`
}

type Job struct {
	ID         string     `json:"id"`
	Action     string     `json:"action"`
	Key        string     `json:"key,omitempty"`
	Value      string     `json:"value,omitempty"`
	Status     string     `json:"status"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	// Step in progress, from the log. Never stored by the watchdog.
	Step string `json:"step,omitempty"`
	// PID is only used by the direct (test) runner.
	PID int `json:"pid,omitempty"`
}

// LogEvent is the payload of the "log" SSE events. Offset is where the next
// read starts: pass it back as ?offset= to resume.
type LogEvent struct {
	Text   string `json:"text"`
	Offset int64  `json:"offset"`
}

type Error struct {
	Error string `json:"error"`
}

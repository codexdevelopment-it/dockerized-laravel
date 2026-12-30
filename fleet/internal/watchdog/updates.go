package watchdog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/api"
)

const updatesTTL = 6 * time.Hour

// imageRule maps an image to the .env variable that picks its tag.
type imageRule struct {
	key string
	// line: how many leading numbers identify a release line (see findNewer).
	line int
	// suffix the compose file appends to the variable; with it the variable
	// holds only the number, without it the whole tag.
	suffix string
	// locked: data directories or indexes tie it to its line, so newer lines
	// are never mentioned.
	locked bool
}

var imageRules = map[string]imageRule{
	"library/php":             {key: "PHP_VERSION", line: 2, suffix: "-fpm-trixie"},
	"library/mariadb":         {key: "MARIADB_VERSION", line: 2, locked: true},
	"library/postgres":        {key: "POSTGRES_VERSION", line: 1, suffix: "-alpine", locked: true},
	"pgvector/pgvector":       {key: "PGVECTOR_VERSION", line: 2, locked: true},
	"library/nginx":           {key: "NGINX_VERSION", line: 2},
	"library/caddy":           {key: "CADDY_VERSION", line: 2},
	"library/redis":           {key: "REDIS_VERSION", line: 2},
	"axllent/mailpit":         {key: "MAILPIT_VERSION", line: 2},
	"getmeili/meilisearch":    {key: "MEILISEARCH_VERSION", line: 2, locked: true},
	"library/phpmyadmin":      {key: "PHPMYADMIN_VERSION", line: 2},
	"soketi/soketi":           {key: "SOKETI_VERSION", line: 2},
	"gotenberg/gotenberg":     {key: "GOTENBERG_VERSION", line: 2},
	"murkrow02/dock-watchdog": {key: "WATCHDOG_VERSION", line: 2},
}

// versionCheck is one version to look up among the tags of an image.
type versionCheck struct {
	rule imageRule
	name string
	cur  version
}

// "1.14.1-php8.5.13-trixie" holds two versions: FrankenPHP's and PHP's.
var frankenRe = regexp.MustCompile(`^(\d+(?:\.\d+)*)(-php)(\d+(?:\.\d+)*)(-.+)$`)

func versionChecks(ref imageRef) []versionCheck {
	if ref.Repo == "dunglas/frankenphp" {
		m := frankenRe.FindStringSubmatch(ref.Tag)
		if m == nil {
			return nil
		}
		f, _ := parseNums(m[1])
		p, _ := parseNums(m[3])
		return []versionCheck{
			{imageRule{key: "PHP_VERSION", line: 2, suffix: m[4]}, "PHP", version{m[1] + m[2], m[4], p}},
			{imageRule{key: "FRANKENPHP_VERSION", line: 2, suffix: m[2] + m[3] + m[4]}, "FrankenPHP", version{"", m[2] + m[3] + m[4], f}},
		}
	}
	rule, ok := imageRules[ref.Repo]
	cur, parsed := parseTag(ref.Tag)
	if !ok || !parsed {
		return nil
	}
	return []versionCheck{{rule, ref.Repo[strings.LastIndex(ref.Repo, "/")+1:], cur}}
}

// versionUpdates turns the tags of an image into report lines. Only a newer
// release of the same line gets an "apply" button.
func versionUpdates(service string, c versionCheck, tags []string) []api.Update {
	var out []api.Update
	n := findNewer(tags, c.cur, c.rule.line)
	if n.patch != nil {
		u := api.Update{Kind: api.KindVersion, Severity: api.SevPatch, Service: service,
			Title: c.name + " " + n.patch.number(), Current: c.cur.number(), Available: n.patch.number()}
		switch c.rule.suffix {
		case "":
			u.Apply = &api.JobRequest{Action: api.ActionSetVersion, Key: c.rule.key, Value: n.patch.String()}
		case c.cur.suffix:
			u.Apply = &api.JobRequest{Action: api.ActionSetVersion, Key: c.rule.key, Value: n.patch.number()}
		}
		out = append(out, u)
	}
	if c.rule.locked {
		return out
	}
	for _, v := range []*version{n.minor, n.major} {
		if v != nil {
			out = append(out, api.Update{Kind: api.KindVersion, Severity: api.SevInfo, Service: service,
				Title: c.name + " " + v.number(), Detail: "New release line: change " + c.rule.key + " in .env and test it first",
				Current: c.cur.number(), Available: v.number()})
		}
	}
	return out
}

// updater collects the updates report in the background and caches it.
type updater struct {
	s       *Server
	mu      sync.Mutex
	last    api.Updates
	running bool
	again   bool
	gate    chan struct{}
}

func newUpdater(s *Server) *updater { return &updater{s: s, gate: make(chan struct{}, 3)} }

func (u *updater) get(refresh bool) api.Updates {
	u.mu.Lock()
	defer u.mu.Unlock()
	if refresh || time.Since(u.last.CheckedAt) > updatesTTL {
		u.startLocked()
	}
	out := u.last
	out.Refreshing = u.running
	if out.Items == nil {
		out.Items = []api.Update{}
	}
	return out
}

// versions lists the pending set-version updates as KEY=VERSION, one per key.
func (u *updater) versions() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	var out []string
	for _, it := range u.last.Items {
		if a := it.Apply; a != nil && a.Action == api.ActionSetVersion &&
			!slices.ContainsFunc(out, func(s string) bool { return strings.HasPrefix(s, a.Key+"=") }) {
			out = append(out, a.Key+"="+a.Value)
		}
	}
	return out
}

// refresh also covers a check already in flight: it may have seen the state
// from before the job that just finished.
func (u *updater) refresh() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.again = u.running
	u.startLocked()
}

func (u *updater) startLocked() {
	if u.running {
		return
	}
	u.running = true
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			res := u.collect(ctx)
			cancel()
			u.mu.Lock()
			u.last = res
			if !u.again {
				u.running = false
				u.mu.Unlock()
				return
			}
			u.again = false
			u.mu.Unlock()
		}
	}()
}

func (u *updater) collect(ctx context.Context) api.Updates {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		res = api.Updates{Items: []api.Update{}}
	)
	run := func(what string, f func() ([]api.Update, error)) {
		wg.Go(func() {
			u.gate <- struct{}{}
			defer func() { <-u.gate }()
			items, err := f()
			mu.Lock()
			defer mu.Unlock()
			res.Items = append(res.Items, items...)
			if err != nil {
				log.Printf("updates: %s: %v", what, err)
				res.Errors = append(res.Errors, what+": "+err.Error())
			}
		})
	}

	cs, err := u.s.docker.project(ctx, u.s.cfg.Project)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
	}
	for _, c := range cs {
		name := c.service()
		ref, local := c.Config.Image, false
		if base := c.Config.Labels[baseImageLabel]; base != "" {
			ref, local = base, true
		} else if name == "app" {
			continue // built before the label existed: nothing to compare with
		}
		run(name+" image", func() ([]api.Update, error) { return u.imageUpdates(ctx, c, ref, local) })
		if c.State.Running {
			run(name+" packages", func() ([]api.Update, error) { return u.packageUpdates(ctx, c, local) })
		}
		if name == "app" && c.State.Running {
			run("laravel", func() ([]api.Update, error) { return u.laravelUpdate(ctx, c) })
			run("composer audit", func() ([]api.Update, error) { return u.composerAudit(ctx, c) })
		}
	}
	run("toolkit", func() ([]api.Update, error) { return u.toolkit(ctx) })
	run("host", func() ([]api.Update, error) { return hostUpdates(u.s.host.snapshot(ctx, true)), nil })
	wg.Wait()

	rank := map[string]int{api.SevSecurity: 0, api.SevPatch: 1, api.SevInfo: 2}
	slices.SortFunc(res.Items, func(a, b api.Update) int {
		if d := rank[a.Severity] - rank[b.Severity]; d != 0 {
			return d
		}
		return strings.Compare(a.Service+a.Kind+a.Title, b.Service+b.Kind+b.Title)
	})
	slices.Sort(res.Errors)
	res.CheckedAt = time.Now().UTC()
	return res
}

func (u *updater) imageUpdates(ctx context.Context, c containerInspect, image string, local bool) ([]api.Update, error) {
	ref := parseRef(image)
	im, err := u.s.docker.image(ctx, c.Image)
	if err != nil {
		return nil, err
	}
	var out []api.Update
	stale := false
	if local {
		ids, err := u.s.registry.diffIDs(ctx, ref, im.Architecture)
		if err != nil {
			return nil, err
		}
		stale = len(im.RootFS.Layers) < len(ids) || !slices.Equal(im.RootFS.Layers[:len(ids)], ids)
	} else {
		if len(im.RepoDigests) == 0 {
			return nil, nil // built by the project (project.yml): no registry to ask
		}
		digest, err := u.s.registry.digest(ctx, ref)
		if err != nil {
			return nil, err
		}
		stale = !slices.ContainsFunc(im.RepoDigests, func(d string) bool { return strings.HasSuffix(d, "@"+digest) })
	}
	if stale {
		what := "Image"
		if local {
			what = "Base image"
		}
		out = append(out, api.Update{Kind: api.KindImage, Severity: api.SevPatch, Service: c.service(),
			Title: what + " rebuilt upstream", Detail: ref.Repo + ":" + ref.Tag,
			Apply: &api.JobRequest{Action: api.ActionPatch}})
	}
	checks := versionChecks(ref)
	if len(checks) == 0 {
		return out, nil
	}
	tags, err := u.s.registry.tags(ctx, ref)
	if err != nil {
		return out, err
	}
	for _, vc := range checks {
		out = append(out, versionUpdates(c.service(), vc, tags)...)
	}
	return out, nil
}

func (u *updater) packageUpdates(ctx context.Context, c containerInspect, local bool) ([]api.Update, error) {
	out, errOut, code, err := u.s.docker.exec(ctx, c.ID, "0", "sh", "-c", packageProbe)
	if err != nil || code == 126 || code == 127 {
		return nil, nil // no shell in the image
	}
	if code != 0 {
		return nil, fmt.Errorf("package check exited with %d: %s", code, lastLine(errOut))
	}
	kind, rest, _ := strings.Cut(out, "\n")
	var pkgs []api.Package
	switch strings.TrimSpace(kind) {
	case "apt":
		pkgs = parseApt(rest)
	case "apk":
		pkgs = parseApk(rest)
	}
	if len(pkgs) == 0 {
		return nil, nil
	}
	up := api.Update{Kind: api.KindPackages, Severity: api.SevInfo, Service: c.service(),
		Title: packagesTitle(pkgs), Packages: pkgs}
	if local {
		// `dock patch` upgrades the packages of the app image.
		up.Severity = api.SevPatch
		if countSecurity(pkgs) > 0 {
			up.Severity = api.SevSecurity
		}
		up.Apply = &api.JobRequest{Action: api.ActionPatch}
	} else {
		up.Detail = "Fixed when the image is rebuilt upstream"
	}
	return []api.Update{up}, nil
}

func packagesTitle(pkgs []api.Package) string {
	t := fmt.Sprintf("%d OS package(s)", len(pkgs))
	if n := countSecurity(pkgs); n > 0 {
		t += fmt.Sprintf(", %d security", n)
	}
	return t
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndex(s, "\n")+1:]
}

func (u *updater) composerAudit(ctx context.Context, c containerInspect) ([]api.Update, error) {
	out, errOut, code, err := u.s.docker.exec(ctx, c.ID, "laravel", "timeout", "120",
		"composer", "audit", "--locked", "--format=json", "--no-interaction", "--no-plugins")
	if err != nil {
		return nil, err
	}
	i := strings.Index(out, "{")
	if i < 0 {
		return nil, fmt.Errorf("exit %d: %s", code, lastLine(errOut))
	}
	return parseComposerAudit(out[i:])
}

type advisory struct {
	Title, CVE, Severity, AffectedVersions string
}

func parseComposerAudit(out string) ([]api.Update, error) {
	var doc struct{ Advisories json.RawMessage }
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, err
	}
	// PHP encodes an empty map as [].
	byPackage := map[string]json.RawMessage{}
	if json.Unmarshal(doc.Advisories, &byPackage) != nil {
		return nil, nil
	}
	var items []api.Update
	for pkg, raw := range byPackage {
		// A list, or a map once entries were filtered out.
		var list []advisory
		if json.Unmarshal(raw, &list) != nil {
			m := map[string]advisory{}
			if err := json.Unmarshal(raw, &m); err != nil {
				return nil, err
			}
			for _, a := range m {
				list = append(list, a)
			}
		}
		if len(list) > 0 {
			items = append(items, composerUpdate(pkg, list))
		}
	}
	return items, nil
}

// composerUpdate sums up the advisories of a package: one row each would bury
// everything else.
func composerUpdate(pkg string, list []advisory) api.Update {
	const show = 5
	order := []string{"critical", "high", "medium", "low"}
	rank := func(a advisory) int {
		if i := slices.Index(order, a.Severity); i >= 0 {
			return i
		}
		return len(order)
	}
	slices.SortFunc(list, func(a, b advisory) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a.Title, b.Title))
	})
	title := fmt.Sprintf("%s: %d advisories", pkg, len(list))
	if len(list) == 1 {
		title = pkg + ": 1 advisory"
	}
	if r := rank(list[0]); r < len(order) {
		title += ", worst " + order[r]
	}
	var lines []string
	for _, a := range list[:min(len(list), show)] {
		lines = append(lines, strings.TrimSpace(a.CVE+" "+a.Title))
	}
	if n := len(list) - show; n > 0 {
		lines = append(lines, fmt.Sprintf("and %d more", n))
	}
	return api.Update{Kind: api.KindComposer, Severity: api.SevSecurity, Service: "app", Title: title, Detail: strings.Join(lines, "; ")}
}

// laravelUpdate looks for a newer laravel/framework of the same major version.
func (u *updater) laravelUpdate(ctx context.Context, c containerInspect) ([]api.Update, error) {
	out, errOut, code, err := u.s.docker.exec(ctx, c.ID, "laravel", "timeout", "120",
		"composer", "show", "laravel/framework", "--locked", "--latest", "--minor-only", "--format=json", "--no-interaction", "--no-plugins")
	if err != nil {
		return nil, err
	}
	i := strings.Index(out, "{")
	if i < 0 {
		return nil, fmt.Errorf("exit %d: %s", code, lastLine(errOut))
	}
	ups, err := parseLaravel(out[i:], u.s.hasLaravelUpdate())
	merge, merged := u.s.hasLaravelMerge(), u.s.readProject(".git/dock/laravel-merged")
	for i := range ups {
		laravelNext(&ups[i], merge, merged)
	}
	return ups, err
}

// laravelNext: with a dock that merges, what is left to do. merged is the
// version on the branch, written by dock.
func laravelNext(up *api.Update, merge bool, merged string) {
	switch {
	case up.Apply == nil || !merge:
	case merged != "" && olderThan(up.Current, merged) && !olderThan(merged, up.Available):
		up.Detail = "Already merged into the branch: deploy to put it online"
		up.Apply = &api.JobRequest{Action: api.ActionDeploy}
	default:
		up.Detail = "Same major version. Merged into the branch once the image builds, online with the next deploy"
	}
}

func parseLaravel(out string, canApply bool) ([]api.Update, error) {
	var doc struct {
		Versions []string
		Latest   string
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, err
	}
	if len(doc.Versions) == 0 || doc.Latest == "" {
		return nil, nil
	}
	cur, latest := strings.TrimPrefix(doc.Versions[0], "v"), strings.TrimPrefix(doc.Latest, "v")
	if !olderThan(cur, latest) {
		return nil, nil
	}
	up := api.Update{Kind: api.KindLaravel, Severity: api.SevPatch, Service: "app", Title: "Laravel " + latest,
		Current: cur, Available: latest, Detail: "Same major version. Pushed as a branch: merge it, then deploy"}
	if canApply {
		up.Apply = &api.JobRequest{Action: api.ActionLaravelUpdate}
	} else {
		up.Detail = "Same major version. The button needs dock 3.3.0 in the project: ./dock update"
	}
	return []api.Update{up}, nil
}

var dockVersionRe = regexp.MustCompile(`(?m)^VERSION="([^"]+)"`)

func (u *updater) toolkit(ctx context.Context) ([]api.Update, error) {
	cur := u.s.dockVersion()
	if cur == "" {
		return nil, errors.New("can't read the dock version of the project")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://raw.githubusercontent.com/"+u.s.cfg.DockRepo+"/main/dock", nil)
	if err != nil {
		return nil, err
	}
	res, err := u.s.registry.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New(res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	m := dockVersionRe.FindSubmatch(b)
	if m == nil || !olderThan(cur, string(m[1])) {
		return nil, nil
	}
	return []api.Update{{Kind: api.KindToolkit, Severity: api.SevInfo, Title: "dock " + string(m[1]),
		Current: cur, Available: string(m[1]), Detail: "Run ./dock update in the app's repository, commit, deploy"}}, nil
}

func hostUpdates(h api.Host) []api.Update {
	var out []api.Update
	if len(h.Packages) > 0 {
		sev := api.SevPatch
		if countSecurity(h.Packages) > 0 {
			sev = api.SevSecurity
		}
		out = append(out, api.Update{Kind: api.KindHost, Severity: sev, Title: "Host: " + packagesTitle(h.Packages),
			Packages: h.Packages, Apply: &api.JobRequest{Action: api.ActionHostUpgrade}})
	}
	if h.RebootRequired {
		out = append(out, api.Update{Kind: api.KindReboot, Severity: api.SevPatch, Title: "Host: reboot required",
			Current: h.KernelRunning, Available: h.KernelInstalled, Apply: &api.JobRequest{Action: api.ActionHostReboot}})
	}
	return out
}

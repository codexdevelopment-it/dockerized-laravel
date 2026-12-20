package watchdog

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/api"
)

const baseImageLabel = "dock.base-image"

type probe struct {
	name string
	user string
	cmd  []string
}

var appProbes = []probe{
	{"php", "", []string{"php", "-v"}},
	{"composer", "laravel", []string{"composer", "--version", "--no-ansi"}},
	{"laravel", "laravel", []string{"php", "artisan", "--version", "--no-ansi"}},
	{"node", "", []string{"node", "-v"}},
}

// serviceProbes by compose service name.
var serviceProbes = map[string][]probe{
	"mariadb":     {{"mariadb", "", []string{"mariadbd", "--version"}}},
	"postgres":    {{"postgres", "", []string{"postgres", "--version"}}},
	"redis":       {{"redis", "", []string{"redis-server", "--version"}}},
	"nginx":       {{"nginx", "", []string{"nginx", "-v"}}},
	"caddy":       {{"caddy", "", []string{"caddy", "version"}}},
	"meilisearch": {{"meilisearch", "", []string{"meilisearch", "--version"}}},
	"mailpit":     {{"mailpit", "", []string{"/mailpit", "version", "--no-release-check"}}},
}

var (
	versionRe = regexp.MustCompile(`\d+(?:\.\d+)+`)
	mariadbRe = regexp.MustCompile(`Ver (\d+(?:\.\d+)+)`)
)

func parseVersion(name, out string) string {
	if name == "mariadb" {
		if m := mariadbRe.FindStringSubmatch(out); m != nil {
			return m[1]
		}
	}
	return versionRe.FindString(out)
}

// prober caches versions per container start: they can't change without a new
// container, and probing boots Laravel.
type prober struct {
	docker *docker
	mu     sync.Mutex
	cache  map[string]probed
}

type probed struct {
	versions map[string]string
	complete bool
	at       time.Time
}

func newProber(d *docker) *prober { return &prober{docker: d, cache: map[string]probed{}} }

func (p *prober) versions(ctx context.Context, c containerInspect) map[string]string {
	if !c.State.Running {
		return map[string]string{}
	}
	key := c.ID + c.State.StartedAt
	p.mu.Lock()
	hit, ok := p.cache[key]
	p.mu.Unlock()
	if ok && (hit.complete || time.Since(hit.at) < 5*time.Minute) {
		return hit.versions
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res := probed{versions: map[string]string{}, complete: true, at: time.Now()}
	probes := serviceProbes[c.service()]
	if c.service() == "app" {
		probes = appProbes
		if strings.Contains(c.Config.Labels[baseImageLabel], "frankenphp") {
			probes = append(slices.Clone(probes), probe{"frankenphp", "", []string{"frankenphp", "version"}})
		}
	}
	for _, pr := range probes {
		out, errOut, code, err := p.docker.exec(ctx, c.ID, pr.user, pr.cmd...)
		// 126/127: not in this image (node in production).
		if err != nil || (code != 0 && code != 126 && code != 127) {
			res.complete = false
			continue
		}
		if v := parseVersion(pr.name, out+errOut); code == 0 && v != "" {
			res.versions[pr.name] = v
		}
	}
	if out, _, code, err := p.docker.exec(ctx, c.ID, "", "cat", "/etc/os-release"); err == nil && code == 0 {
		res.versions["os"] = osName(out)
	}
	p.mu.Lock()
	if len(p.cache) > 100 {
		clear(p.cache)
	}
	p.cache[key] = res
	p.mu.Unlock()
	return res.versions
}

// osName reads PRETTY_NAME from an os-release file.
func osName(release string) string {
	for line := range strings.Lines(release) {
		if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

func (s *Server) stack(ctx context.Context) (api.Stack, error) {
	cs, err := s.docker.project(ctx, s.cfg.Project)
	if err != nil {
		return api.Stack{}, err
	}
	out := api.Stack{Containers: make([]api.Container, len(cs))}
	var wg sync.WaitGroup
	for i, c := range cs {
		wg.Go(func() {
			a := api.Container{
				ID: c.ID[:12], Name: strings.TrimPrefix(c.Name, "/"), Service: c.service(),
				Image: c.Config.Image, BaseImage: c.Config.Labels[baseImageLabel],
				State: c.State.Status, StartedAt: c.State.StartedAt, Digest: c.Image,
			}
			if c.State.Health != nil {
				a.Health = c.State.Health.Status
			}
			if im, err := s.docker.image(ctx, c.Image); err == nil {
				a.Created = im.Created
				if len(im.RepoDigests) > 0 {
					_, a.Digest, _ = strings.Cut(im.RepoDigests[0], "@")
				}
			}
			a.Versions = s.prober.versions(ctx, c)
			out.Containers[i] = a
		})
	}
	wg.Wait()
	slices.SortFunc(out.Containers, func(a, b api.Container) int {
		// app first, then by name
		if (a.Service == "app") != (b.Service == "app") {
			if a.Service == "app" {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

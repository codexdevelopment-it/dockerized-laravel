package watchdog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const manifestTypes = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

// imageRef is a parsed image reference.
type imageRef struct{ Host, Repo, Tag string }

func parseRef(ref string) imageRef {
	ref, _, _ = strings.Cut(ref, "@")
	r := imageRef{Host: "docker.io", Tag: "latest"}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref, r.Tag = ref[:i], ref[i+1:]
	}
	if first, rest, ok := strings.Cut(ref, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		r.Host, ref = first, rest
	}
	if r.Host == "docker.io" && !strings.Contains(ref, "/") {
		ref = "library/" + ref
	}
	r.Repo = ref
	return r
}

// registry is an anonymous registry v2 client (Docker Hub, GHCR, Quay).
type registry struct {
	http   *http.Client
	base   func(host string) string
	agent  string
	mu     sync.Mutex
	tokens map[string]regToken
	diffs  map[string][]string // platform manifest digest -> diff ids
}

type regToken struct {
	value   string
	expires time.Time
}

func newRegistry(version string) *registry {
	return &registry{
		http:   &http.Client{Timeout: 30 * time.Second},
		agent:  "dock-watchdog/" + version,
		tokens: map[string]regToken{}, diffs: map[string][]string{},
		base: func(host string) string {
			if host == "docker.io" {
				host = "registry-1.docker.io"
			}
			return "https://" + host
		},
	}
}

var challengeRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

func (r *registry) request(ctx context.Context, method string, ref imageRef, path string) (*http.Response, error) {
	cacheKey := ref.Host + "/" + ref.Repo
	u := path
	if !strings.HasPrefix(path, "http") {
		u = r.base(ref.Host) + path
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", manifestTypes)
		req.Header.Set("User-Agent", r.agent)
		r.mu.Lock()
		t := r.tokens[cacheKey]
		r.mu.Unlock()
		if t.value != "" && time.Now().Before(t.expires) {
			req.Header.Set("Authorization", "Bearer "+t.value)
		}
		res, err := r.http.Do(req)
		if err != nil {
			return nil, err
		}
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			res.Body.Close()
			if err := r.login(ctx, cacheKey, ref, res.Header.Get("WWW-Authenticate")); err != nil {
				return nil, err
			}
			continue
		}
		if res.StatusCode != http.StatusOK {
			res.Body.Close()
			return nil, fmt.Errorf("registry %s/%s: %s", ref.Host, ref.Repo, res.Status)
		}
		return res, nil
	}
}

func (r *registry) login(ctx context.Context, cacheKey string, ref imageRef, challenge string) error {
	p := map[string]string{}
	for _, m := range challengeRe.FindAllStringSubmatch(challenge, -1) {
		p[m[1]] = m[2]
	}
	if !strings.HasPrefix(challenge, "Bearer ") || p["realm"] == "" {
		return fmt.Errorf("registry %s/%s needs credentials", ref.Host, ref.Repo)
	}
	q := url.Values{"scope": {"repository:" + ref.Repo + ":pull"}}
	if p["service"] != "" {
		q.Set("service", p["service"])
	}
	req, err := http.NewRequestWithContext(ctx, "GET", p["realm"]+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", r.agent)
	res, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("registry %s/%s: token: %s", ref.Host, ref.Repo, res.Status)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body); err != nil {
		return err
	}
	if body.Token == "" {
		body.Token = body.AccessToken
	}
	ttl := time.Duration(max(body.ExpiresIn, 60)-10) * time.Second
	r.mu.Lock()
	r.tokens[cacheKey] = regToken{body.Token, time.Now().Add(ttl)}
	r.mu.Unlock()
	return nil
}

// digest of a tag, with HEAD: Docker Hub doesn't count it as a pull.
func (r *registry) digest(ctx context.Context, ref imageRef) (string, error) {
	res, err := r.request(ctx, "HEAD", ref, "/v2/"+ref.Repo+"/manifests/"+ref.Tag)
	if err != nil {
		return "", err
	}
	res.Body.Close()
	d := res.Header.Get("Docker-Content-Digest")
	if d == "" {
		return "", fmt.Errorf("registry %s/%s: no digest for %s", ref.Host, ref.Repo, ref.Tag)
	}
	return d, nil
}

func (r *registry) get(ctx context.Context, ref imageRef, path string, out any) error {
	res, err := r.request(ctx, "GET", ref, path)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(out)
}

// diffIDs returns the layer ids of a tag for one architecture. Locally built
// images don't record the digest of their base, but their first layers are the
// base's: comparing them tells whether the base moved. Cached by digest.
func (r *registry) diffIDs(ctx context.Context, ref imageRef, arch string) ([]string, error) {
	digest, err := r.digest(ctx, ref)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	ids := r.diffs[digest+arch]
	r.mu.Unlock()
	if ids != nil {
		return ids, nil
	}
	var m struct {
		Config    struct{ Digest string }
		Manifests []struct {
			Digest   string
			Platform struct{ OS, Architecture string }
		}
	}
	if err := r.get(ctx, ref, "/v2/"+ref.Repo+"/manifests/"+digest, &m); err != nil {
		return nil, err
	}
	if len(m.Manifests) > 0 {
		child := ""
		for _, x := range m.Manifests {
			if x.Platform.OS == "linux" && x.Platform.Architecture == arch {
				child = x.Digest
				break
			}
		}
		if child == "" {
			return nil, fmt.Errorf("%s:%s has no linux/%s image", ref.Repo, ref.Tag, arch)
		}
		if err := r.get(ctx, ref, "/v2/"+ref.Repo+"/manifests/"+child, &m); err != nil {
			return nil, err
		}
	}
	var cfg struct {
		RootFS struct {
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := r.get(ctx, ref, "/v2/"+ref.Repo+"/blobs/"+m.Config.Digest, &cfg); err != nil {
		return nil, err
	}
	if len(cfg.RootFS.DiffIDs) == 0 {
		return nil, fmt.Errorf("%s:%s: empty image config", ref.Repo, ref.Tag)
	}
	r.mu.Lock()
	r.diffs[digest+arch] = cfg.RootFS.DiffIDs
	r.mu.Unlock()
	return cfg.RootFS.DiffIDs, nil
}

var nextRe = regexp.MustCompile(`<([^>]+)>;\s*rel="?next"?`)

func (r *registry) tags(ctx context.Context, ref imageRef) ([]string, error) {
	var all []string
	path := "/v2/" + ref.Repo + "/tags/list?n=1000"
	for range 50 {
		res, err := r.request(ctx, "GET", ref, path)
		if err != nil {
			return nil, err
		}
		var page struct{ Tags []string }
		err = json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(&page)
		res.Body.Close()
		if err != nil {
			return nil, err
		}
		all = append(all, page.Tags...)
		m := nextRe.FindStringSubmatch(res.Header.Get("Link"))
		if m == nil {
			return all, nil
		}
		// Relative links only: never follow (with our token) to another host.
		next, err := url.Parse(m[1])
		if err != nil {
			return nil, err
		}
		path = next.RequestURI()
	}
	return all, nil
}

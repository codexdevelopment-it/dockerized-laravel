// Package watchdog implements the per-stack agent: a read-only view of the
// stack and its host, plus a closed list of actions run through ./dock.
package watchdog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/api"
)

type Config struct {
	Version     string
	Project     string // compose project = CONTAINER_NAME
	ProjectRoot string // absolute, on the host
	EnvFile     string
	Env         string
	ServerKind  string
	DBDriver    string
	DockRepo    string
	Port        int
	KeyFile     string
	DockerSock  string
	UID, GID    int
	Direct      bool
}

type Server struct {
	cfg      Config
	docker   *docker
	prober   *prober
	registry *registry
	updates  *updater
	host     *hostProbe
	exec     executor
	jobs     *jobStore
}

func New(cfg Config) (*Server, error) {
	if readKey(cfg.KeyFile) == "" {
		return nil, fmt.Errorf("%s: missing key or shorter than %d characters", cfg.KeyFile, minKeyLen)
	}
	if cfg.Project == "" || !filepath.IsAbs(cfg.ProjectRoot) || !filepath.IsAbs(cfg.EnvFile) {
		return nil, errors.New("CONTAINER_NAME, DOCK_PROJECT_ROOT and DOCK_ENV_FILE (absolute) are required")
	}
	s := &Server{cfg: cfg, docker: newDocker(cfg.DockerSock), registry: newRegistry(cfg.Version)}
	s.prober = newProber(s.docker)
	s.host = &hostProbe{s: s}
	s.updates = newUpdater(s)
	if cfg.Direct {
		s.exec = directExec{cfg.ProjectRoot}
	} else {
		s.exec = nsExec{cfg.ProjectRoot, cfg.UID, cfg.GID}
	}
	dir := filepath.Join(cfg.ProjectRoot, ".git/dock/watchdog/jobs")
	s.jobs = &jobStore{s: s, hostDir: dir, dir: s.exec.path(dir), uid: cfg.UID, gid: cfg.GID,
		onDone: func(api.Job) {
			s.host.invalidate()
			s.updates.refresh()
		}}
	s.jobs.resume()
	return s, nil
}

// Handler returns the API. Everything but /healthz needs the key.
func (s *Server) Handler() http.Handler {
	v1 := http.NewServeMux()
	v1.HandleFunc("GET /v1/info", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, s.info()) })
	v1.HandleFunc("GET /v1/stack", func(w http.ResponseWriter, r *http.Request) {
		st, err := s.stack(r.Context())
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, st)
	})
	v1.HandleFunc("GET /v1/updates", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.updates.get(r.URL.Query().Get("refresh") == "1"))
	})
	v1.HandleFunc("GET /v1/host", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.host.snapshot(r.Context(), false))
	})
	v1.HandleFunc("GET /v1/logs/{service}", s.handleLogs)
	v1.HandleFunc("GET /v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		jobs := s.jobs.list()
		for i := range jobs {
			jobs[i] = s.jobs.withStep(jobs[i])
		}
		writeJSON(w, http.StatusOK, jobs)
	})
	v1.HandleFunc("POST /v1/jobs", s.handleStartJob)
	v1.HandleFunc("GET /v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		j, err := s.jobs.get(r.PathValue("id"))
		if err != nil {
			writeError(w, http.StatusNotFound, "no such job")
			return
		}
		writeJSON(w, http.StatusOK, s.jobs.withStep(j))
	})
	v1.HandleFunc("GET /v1/jobs/{id}/stream", s.handleJobStream)
	// Reserved for phase 2 (remote shell, table browser).
	reserved := func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotImplemented, "not implemented")
	}
	v1.HandleFunc("/v1/exec", reserved)
	v1.HandleFunc("/v1/db", reserved)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	mux.Handle("/", newAuth(s.cfg.KeyFile).wrap(v1))
	return mux
}

func (s *Server) info() api.Info {
	in := api.Info{
		WatchdogVersion: s.cfg.Version, DockVersion: s.dockVersion(), Project: s.cfg.Project,
		Env: s.cfg.Env, Server: s.cfg.ServerKind, DBDriver: s.cfg.DBDriver, Port: s.cfg.Port,
		HostID: s.hostID(), Hostname: s.hostname(), Git: s.git(), Capabilities: []string{}, Time: time.Now().UTC(),
	}
	if s.exec.supported() == nil {
		in.Capabilities = []string{api.ActionDeploy, api.ActionPatch, api.ActionRestart, api.ActionSetVersion, api.ActionUpdate}
		if s.hasComposerFix() {
			in.Capabilities = append(in.Capabilities, api.ActionComposerFix)
		}
		if s.hasLaravelUpdate() {
			in.Capabilities = append(in.Capabilities, api.ActionLaravelUpdate)
			if s.hasLaravelMerge() {
				in.Capabilities = append(in.Capabilities, api.CapLaravelMerge)
			}
		}
		if s.exec.hostActions() {
			in.Capabilities = append(in.Capabilities, api.ActionHostUpgrade, api.ActionHostReboot,
				api.ActionHostRebootSchedule, api.ActionHostRebootCancel)
		}
	}
	// "<ok|failed> <sha> <UTC time> [detail]", written by dock.
	if f := strings.SplitN(s.readProject(".git/dock/autodeploy-last"), " ", 4); len(f) >= 3 {
		in.LastDeploy = &api.LastDeploy{Status: f[0], Commit: f[1], At: f[2]}
		if len(f) == 4 {
			in.LastDeploy.Detail = f[3]
		}
	}
	return in
}

func (s *Server) readProject(rel string) string {
	b, _ := os.ReadFile(s.exec.path(filepath.Join(s.cfg.ProjectRoot, rel)))
	return strings.TrimSpace(string(b))
}

// hasComposerFix: the watchdog can be newer than the project's dock.
func (s *Server) hasComposerFix() bool {
	return s.readProject("scripts/lib/composer-fix.sh") != ""
}

func (s *Server) hasLaravelUpdate() bool {
	return strings.Contains(s.readProject("scripts/lib/composer-fix.sh"), "--laravel)")
}

func (s *Server) hasLaravelMerge() bool {
	return strings.Contains(s.readProject("scripts/lib/composer-fix.sh"), "--merge)")
}

func (s *Server) dockVersion() string {
	if m := dockVersionRe.FindStringSubmatch(s.readProject("dock")); m != nil {
		return m[1]
	}
	return ""
}

// git reads HEAD from the files: no git binary in this image.
func (s *Server) git() api.Git {
	head := s.readProject(".git/HEAD")
	ref, ok := strings.CutPrefix(head, "ref: ")
	if !ok {
		return api.Git{Head: head}
	}
	g := api.Git{Branch: strings.TrimPrefix(ref, "refs/heads/"), Head: s.readProject(filepath.Join(".git", filepath.Clean("/"+ref)))}
	if g.Head == "" {
		for line := range strings.Lines(s.readProject(".git/packed-refs")) {
			if sha, name, ok := strings.Cut(strings.TrimSpace(line), " "); ok && name == ref {
				g.Head = sha
			}
		}
	}
	return g
}

func (s *Server) handleStartJob(w http.ResponseWriter, r *http.Request) {
	var req api.JobRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	j, err := s.jobs.start(req)
	switch {
	case errors.Is(err, errBusy):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errBadJob):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
	default:
		writeJSON(w, http.StatusAccepted, j)
	}
}

func (s *Server) handleJobStream(w http.ResponseWriter, r *http.Request) {
	if _, err := s.jobs.get(r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, "no such job")
		return
	}
	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	ev := newSSE(w)
	j, err := s.jobs.stream(r.Context(), r.PathValue("id"), max(offset, 0),
		func(e api.LogEvent) error { return ev.send("log", e) }, ev.ping)
	if err == nil {
		ev.send("end", j)
	}
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	cs, err := s.docker.project(r.Context(), s.cfg.Project)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	tail, err := strconv.Atoi(r.URL.Query().Get("tail"))
	if err != nil || tail < 1 || tail > 5000 {
		tail = 200
	}
	for _, c := range cs {
		if c.service() != r.PathValue("service") {
			continue
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		ev := newSSE(w)
		lines := make(chan string, 256)
		go func() {
			defer close(lines)
			err := s.docker.logs(ctx, c, tail, r.URL.Query().Get("follow") == "1", func(l string) error {
				select {
				case lines <- l:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			if err != nil && ctx.Err() == nil {
				log.Printf("logs %s: %v", c.Name, err)
			}
		}()
		ping := time.NewTicker(15 * time.Second)
		defer ping.Stop()
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					ev.send("end", struct{}{})
					return
				}
				if ev.send("log", api.LogEvent{Text: l + "\n"}) != nil {
					return
				}
			case <-ping.C:
				if ev.ping() != nil {
					return
				}
			}
		}
	}
	writeError(w, http.StatusNotFound, "no such service")
}

// sse writes Server-Sent Events. Each write gets its own deadline, so a dead
// client can't hold the handler forever.
type sse struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func newSSE(w http.ResponseWriter) *sse {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	e := &sse{w, http.NewResponseController(w)}
	// The server's ReadTimeout would cancel the request mid-stream.
	e.rc.SetReadDeadline(time.Time{})
	e.rc.Flush()
	return e
}

func (e *sse) write(s string) error {
	e.rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if _, err := e.w.Write([]byte(s)); err != nil {
		return err
	}
	return e.rc.Flush()
}

func (e *sse) send(event string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return e.write("event: " + event + "\ndata: " + string(b) + "\n\n")
}

func (e *sse) ping() error { return e.write(": ping\n\n") }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, api.Error{Error: msg})
}

// Package panel implements the fleet panel: login, registered servers, last
// known state of each, and a proxy for actions and live logs.
package panel

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/api"
)

//go:embed ui
var uiFiles embed.FS

const (
	cookieName   = "dock_panel"
	sessionTTL   = 7 * 24 * time.Hour
	minPassword  = 12
	passwordHash = "password_hash"
)

type Config struct {
	Version string
	DataDir string
	// Password, when set, replaces the stored one at startup.
	Password string
	Secret   string
	// AnyHost accepts watchdogs outside the tailnet (local trials).
	AnyHost bool
}

type Panel struct {
	cfg        Config
	st         *store
	cl         *client
	poll       *poller
	setupToken string // printed in the logs until a password exists

	mu       sync.Mutex
	fails    int
	failedAt time.Time
}

func New(cfg Config) (*Panel, error) {
	st, err := openStore(cfg.DataDir, cfg.Secret)
	if err != nil {
		return nil, err
	}
	p := &Panel{cfg: cfg, st: st, cl: newClient()}
	p.poll = newPoller(st, p.cl)
	hash, err := st.setting(passwordHash)
	if err != nil {
		return nil, err
	}
	switch {
	case cfg.Password != "":
		if bcrypt.CompareHashAndPassword([]byte(hash), []byte(cfg.Password)) != nil {
			if err := p.setPassword(cfg.Password); err != nil {
				return nil, err
			}
		}
	case hash == "":
		p.setupToken = randomToken(9)
		log.Printf("no password yet: open the panel and use setup code %s", p.setupToken)
	}
	if cfg.Secret == "" {
		log.Print("PANEL_SECRET is not set: the watchdog keys are stored unencrypted in /data")
	}
	return p, nil
}

func (p *Panel) Run(ctx context.Context) {
	go p.poll.follow(ctx)
	p.poll.run(ctx)
}
func (p *Panel) Close() error { return p.st.db.Close() }

func randomToken(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (p *Panel) setPassword(pw string) error {
	// bcrypt reads 72 bytes at most.
	if len(pw) < minPassword || len(pw) > 72 {
		return errors.New("the password must be 12 to 72 bytes long")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	if err != nil {
		return err
	}
	if err := p.st.deleteSessions(); err != nil {
		return err
	}
	return p.st.setSetting(passwordHash, string(h))
}

func (p *Panel) Handler() http.Handler {
	mux := http.NewServeMux()
	ui, _ := fs.Sub(uiFiles, "ui")
	mux.Handle("GET /", http.FileServerFS(ui))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	// One route per method: a bare "/mcp" conflicts with "GET /".
	agents := p.mcpHandler()
	for _, m := range []string{"GET", "POST", "DELETE"} {
		mux.Handle(m+" /mcp", agents)
	}
	mux.HandleFunc("GET /api/session", p.handleSession)
	mux.HandleFunc("POST /api/setup", p.handleSetup)
	mux.HandleFunc("POST /api/login", p.handleLogin)

	in := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if c, err := r.Cookie(cookieName); err != nil || !p.st.validSession(c.Value) {
				writeError(w, http.StatusUnauthorized, "not logged in")
				return
			}
			h(w, r)
		})
	}
	in("POST /api/logout", p.handleLogout)
	in("GET /api/fleet", p.handleFleet)
	in("GET /api/audit", p.handleAudit)
	in("GET /api/tokens", p.handleTokens)
	in("POST /api/tokens", p.handleAddToken)
	in("DELETE /api/tokens/{id}", p.handleDeleteToken)
	in("POST /api/servers", p.handleAddServer)
	in("DELETE /api/servers/{id}", p.withServer(p.handleDeleteServer))
	in("POST /api/servers/{id}/refresh", p.withServer(p.handleRefresh))
	in("GET /api/servers/{id}/jobs", p.withServer(p.handleJobs))
	in("POST /api/servers/{id}/jobs", p.withServer(p.handleStartJob))
	in("GET /api/servers/{id}/jobs/{job}/stream", p.withServer(func(w http.ResponseWriter, r *http.Request, s server) {
		p.proxyStream(w, r, s, "/v1/jobs/"+url.PathEscape(r.PathValue("job"))+"/stream", "offset")
	}))
	in("GET /api/servers/{id}/logs/{service}", p.withServer(func(w http.ResponseWriter, r *http.Request, s server) {
		p.proxyStream(w, r, s, "/v1/logs/"+url.PathEscape(r.PathValue("service")), "tail", "follow")
	}))

	// Refuses cross-site writes; the cookie is SameSite=Strict as well.
	guarded := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		guarded.ServeHTTP(w, r)
	})
}

func source(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

func (p *Panel) audit(r *http.Request, action, server, detail string) {
	if err := p.st.audit(source(r), action, server, detail); err != nil {
		log.Print(err)
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return false
	}
	return true
}

// --- session -----------------------------------------------------------------

func (p *Panel) needsSetup() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.setupToken
}

func (p *Panel) handleSession(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": err == nil && p.st.validSession(c.Value),
		"setup":         p.needsSetup() != "", "version": p.cfg.Version,
	})
}

func (p *Panel) handleSetup(w http.ResponseWriter, r *http.Request) {
	var in struct{ Token, Password string }
	if !decode(w, r, &in) || p.throttled(w) {
		return
	}
	token := p.needsSetup()
	if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(in.Token)) != 1 {
		p.countFailure()
		writeError(w, http.StatusForbidden, "wrong setup code (see the panel's logs)")
		return
	}
	if err := p.setPassword(in.Password); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	p.mu.Lock()
	p.setupToken = ""
	p.mu.Unlock()
	p.audit(r, "setup", "", "")
	p.startSession(w, r)
}

func (p *Panel) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Password string }
	if !decode(w, r, &in) || p.throttled(w) {
		return
	}
	hash, err := p.st.setting(passwordHash)
	if err != nil || hash == "" || bcrypt.CompareHashAndPassword([]byte(hash), []byte(in.Password)) != nil {
		p.countFailure()
		p.audit(r, "login failed", "", "")
		writeError(w, http.StatusForbidden, "wrong password")
		return
	}
	p.mu.Lock()
	p.fails = 0
	p.mu.Unlock()
	p.audit(r, "login", "", "")
	p.startSession(w, r)
}

// throttled: after 5 failures, one attempt every 2^n seconds (max 5 minutes).
// Global, not per address: behind a proxy they all look the same.
func (p *Panel) throttled(w http.ResponseWriter) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fails < 5 {
		return false
	}
	wait := min(time.Second<<min(p.fails-5, 10), 5*time.Minute) - time.Since(p.failedAt)
	if wait <= 0 {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
	writeError(w, http.StatusTooManyRequests, "too many failed attempts: retry in "+wait.Round(time.Second).String())
	return true
}

func (p *Panel) countFailure() {
	p.mu.Lock()
	p.fails++
	p.failedAt = time.Now()
	p.mu.Unlock()
}

func (p *Panel) startSession(w http.ResponseWriter, r *http.Request) {
	token := randomToken(32)
	if err := p.st.addSession(token, time.Now().Add(sessionTTL)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	setCookie(w, r, token, int(sessionTTL.Seconds()))
	writeJSON(w, http.StatusOK, struct{}{})
}

func setCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
}

func (p *Panel) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		p.st.deleteSession(c.Value)
	}
	setCookie(w, r, "", -1)
	writeJSON(w, http.StatusOK, struct{}{})
}

// --- servers -----------------------------------------------------------------

func (p *Panel) withServer(h func(http.ResponseWriter, *http.Request, server)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		s, err := p.st.server(id)
		if errors.Is(err, errNotFound) {
			writeError(w, http.StatusNotFound, "no such server")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		h(w, r, s)
	}
}

type fleetItem struct {
	server
	Snapshot   snapshot `json:"snapshot"`
	RunningJob *api.Job `json:"running_job,omitempty"`
}

func (p *Panel) fleet() ([]fleetItem, error) {
	servers, err1 := p.st.servers()
	snaps, err2 := p.st.snapshots()
	running, err3 := p.st.runningJobs()
	if err := errors.Join(err1, err2, err3); err != nil {
		return nil, err
	}
	out := []fleetItem{}
	for _, s := range servers {
		it := fleetItem{server: s, Snapshot: snaps[s.ID]}
		if j, ok := running[s.ID]; ok {
			it.RunningJob = &j
		}
		out = append(out, it)
	}
	return out, nil
}

func (p *Panel) handleFleet(w http.ResponseWriter, r *http.Request) {
	out, err := p.fleet()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (p *Panel) handleAudit(w http.ResponseWriter, r *http.Request) {
	log, err := p.st.auditLog()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, log)
}

func (p *Panel) handleAddServer(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name, DSN string }
	if !decode(w, r, &in) {
		return
	}
	base, key, err := parseDSN(in.DSN, p.cfg.AnyHost)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var info api.Info
	if err := p.cl.json(ctx, server{URL: base, key: key}, "GET", "/v1/info", nil, &info); err != nil {
		writeError(w, http.StatusBadGateway, "can't connect to the watchdog: "+err.Error())
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = info.Project
	}
	id, err := p.st.putServer(name, base, key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	p.audit(r, "add server", name, base)
	s := server{ID: id, Name: name, URL: base, key: key}
	go p.poll.poll(context.WithoutCancel(r.Context()), s)
	writeJSON(w, http.StatusCreated, s)
}

func (p *Panel) handleDeleteServer(w http.ResponseWriter, r *http.Request, s server) {
	if err := p.st.deleteServer(s.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	p.audit(r, "remove server", s.Name, s.URL)
	writeJSON(w, http.StatusOK, struct{}{})
}

// refresh asks the watchdog to look for updates again (in background there)
// and reads its state now.
func (p *Panel) refresh(ctx context.Context, s server) error {
	var up api.Updates
	if err := p.cl.json(ctx, s, "GET", "/v1/updates?refresh=1", nil, &up); err != nil {
		return err
	}
	p.poll.poll(ctx, s)
	return nil
}

func (p *Panel) handleRefresh(w http.ResponseWriter, r *http.Request, s server) {
	if err := p.refresh(r.Context(), s); err != nil {
		writeUpstream(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (p *Panel) handleJobs(w http.ResponseWriter, r *http.Request, s server) {
	jobs, err := p.st.jobs(s.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, jobs)
}

func (p *Panel) handleStartJob(w http.ResponseWriter, r *http.Request, s server) {
	var in api.JobRequest
	if !decode(w, r, &in) {
		return
	}
	j, err := p.startJob(r.Context(), source(r), s, in)
	if err != nil {
		writeUpstream(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, j)
}

func (p *Panel) startJob(ctx context.Context, who string, s server, in api.JobRequest) (api.Job, error) {
	var j api.Job
	// Logged before it runs: an action must never go unrecorded.
	if err := p.st.audit(who, in.Action, s.Name, strings.Join(strings.Fields(in.Key+" "+in.Value+" "+in.At), " ")); err != nil {
		return j, &apiError{http.StatusInternalServerError, err.Error()}
	}
	if err := p.cl.json(ctx, s, "POST", "/v1/jobs", in, &j); err != nil {
		if e := p.st.audit(who, in.Action+" refused", s.Name, err.Error()); e != nil {
			log.Print(e)
		}
		return j, err
	}
	if err := p.st.saveJobs(s.ID, j); err != nil {
		log.Print(err)
	}
	return j, nil
}

// proxyStream relays Server-Sent Events, forwarding only the named parameters.
func (p *Panel) proxyStream(w http.ResponseWriter, r *http.Request, s server, path string, params ...string) {
	q := url.Values{}
	for _, k := range params {
		if v := r.URL.Query().Get(k); v != "" {
			q.Set(k, v)
		}
	}
	res, err := p.cl.do(r.Context(), s, "GET", path+"?"+q.Encode(), nil)
	if err != nil {
		writeUpstream(w, err)
		return
	}
	defer res.Body.Close()
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc.Flush()
	buf := make([]byte, 32<<10)
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
			rc.Flush()
		}
		if err != nil {
			return
		}
	}
}

// writeUpstream relays a watchdog error. Its 401 means a wrong watchdog key,
// not an expired panel session.
func writeUpstream(w http.ResponseWriter, err error) {
	var e *apiError
	if errors.As(err, &e) && e.code != http.StatusUnauthorized {
		writeError(w, e.code, e.msg)
		return
	}
	writeError(w, http.StatusBadGateway, "watchdog: "+err.Error())
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, api.Error{Error: msg})
}

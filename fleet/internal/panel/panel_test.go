package panel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/api"
)

const (
	wdKey    = "0123456789abcdef0123456789abcdef0123456789a"
	password = "correct horse battery"
)

// fakeWatchdog answers like a real one and records the actions it got.
func fakeWatchdog(t *testing.T) (*httptest.Server, *[]api.JobRequest) {
	var got []api.JobRequest
	mux := http.NewServeMux()
	reply := func(v any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(v) }
	}
	mux.HandleFunc("GET /v1/info", reply(api.Info{Project: "shop", Port: 9700}))
	mux.HandleFunc("GET /v1/stack", reply(api.Stack{}))
	mux.HandleFunc("GET /v1/host", reply(api.Host{PublicIPs: []string{"203.0.113.9", "10.0.0.1", "127.0.0.1"}}))
	mux.HandleFunc("GET /v1/updates", reply(api.Updates{}))
	mux.HandleFunc("GET /v1/jobs", reply([]api.Job{{ID: "20260101-000000-aaaaaa", Action: "patch", Status: api.JobOK}}))
	mux.HandleFunc("POST /v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		var req api.JobRequest
		json.NewDecoder(r.Body).Decode(&req)
		got = append(got, req)
		if req.Action == "deploy" {
			writeError(w, http.StatusConflict, "another job is running")
			return
		}
		writeJSON(w, http.StatusAccepted, api.Job{ID: "20260101-000000-aaaaaa", Action: req.Action, Status: api.JobRunning})
	})
	mux.HandleFunc("GET /v1/jobs/{id}", reply(api.Job{ID: "20260101-000000-aaaaaa", Action: "patch", Status: api.JobOK}))
	mux.HandleFunc("GET /v1/jobs/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "event: log\ndata: %s\n\n", r.URL.RawQuery)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+wdKey {
			writeError(w, 401, "missing or wrong key")
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

type browser struct {
	t    *testing.T
	c    *http.Client
	base string
}

func (b browser) do(method, path string, body any, headers ...string) (int, string) {
	b.t.Helper()
	var rd io.Reader
	if body != nil {
		j, _ := json.Marshal(body)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, b.base+path, rd)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(out)
}

func newPanel(t *testing.T, cfg Config) (*Panel, browser) {
	t.Helper()
	if cfg.DataDir == "" {
		cfg.DataDir = t.TempDir()
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	p.poll.dial = func(addr string) bool { return addr == "203.0.113.9:9700" }
	srv := httptest.NewServer(p.Handler())
	t.Cleanup(func() { srv.Close(); p.Close() })
	jar, _ := cookiejar.New(nil)
	return p, browser{t, &http.Client{Jar: jar}, srv.URL}
}

func TestPanelFlow(t *testing.T) {
	wd, got := fakeWatchdog(t)
	p, b := newPanel(t, Config{AnyHost: true, Secret: "s3cret"})
	for _, path := range []string{"/api/fleet", "/api/audit", "/api/servers/1/jobs", "/api/servers/1/logs/app"} {
		if c, _ := b.do("GET", path, nil); c != 401 {
			t.Errorf("%s without login: %d", path, c)
		}
	}
	if c, _ := b.do("POST", "/api/setup", map[string]string{"token": "nope", "password": password}); c != 403 {
		t.Errorf("wrong setup code: %d", c)
	}
	if c, _ := b.do("POST", "/api/setup", map[string]string{"token": p.setupToken, "password": "short"}); c != 422 {
		t.Errorf("short password: %d", c)
	}
	if c, body := b.do("POST", "/api/setup", map[string]string{"token": p.setupToken, "password": password}); c != 200 {
		t.Fatalf("setup: %d %s", c, body)
	}
	if c, _ := b.do("POST", "/api/setup", map[string]string{"token": "", "password": password}); c != 403 {
		t.Errorf("second setup: %d", c)
	}

	dsn := strings.Replace(wd.URL, "http://", "dockwatch://", 1) + "#" + wdKey
	if c, _ := b.do("POST", "/api/servers", map[string]string{"dsn": dsn}, "Sec-Fetch-Site", "cross-site"); c != 403 {
		t.Errorf("cross-site write: %d", c)
	}
	if c, body := b.do("POST", "/api/servers", map[string]string{"dsn": dsn[:len(dsn)-1] + "X"}); c != 502 {
		t.Errorf("wrong key: %d %s", c, body)
	}
	c, body := b.do("POST", "/api/servers", map[string]string{"dsn": dsn})
	if c != 201 || !strings.Contains(body, `"name":"shop"`) || strings.Contains(body, wdKey) {
		t.Fatalf("add: %d %s", c, body)
	}
	s, err := p.st.server(1)
	if err != nil || s.key != wdKey {
		t.Fatalf("stored key: %v", err)
	}
	var raw string
	p.st.db.QueryRow(`SELECT key FROM servers`).Scan(&raw)
	if !strings.HasPrefix(raw, encPrefix) {
		t.Error("key stored in clear with PANEL_SECRET set")
	}

	p.poll.poll(t.Context(), s)
	_, body = b.do("GET", "/api/fleet", nil)
	if !strings.Contains(body, `"online":true`) || !strings.Contains(body, `"exposed":["203.0.113.9:9700"]`) || strings.Contains(body, wdKey) {
		t.Errorf("fleet: %s", body)
	}

	if c, body := b.do("POST", "/api/servers/1/jobs", api.JobRequest{Action: "set-version", Key: "PHP_VERSION", Value: "8.5.14"}); c != 202 {
		t.Errorf("job: %d %s", c, body)
	}
	if c, _ := b.do("POST", "/api/servers/1/jobs", api.JobRequest{Action: "deploy"}); c != 409 {
		t.Errorf("busy: %d", c)
	}
	if len(*got) != 2 || (*got)[0].Value != "8.5.14" {
		t.Errorf("watchdog got %+v", *got)
	}
	if _, body := b.do("GET", "/api/servers/1/jobs/20260101-000000-aaaaaa/stream?offset=7&evil=1", nil); !strings.Contains(body, "data: offset=7\n") {
		t.Errorf("stream: %s", body)
	}
	if _, body := b.do("GET", "/api/audit", nil); !strings.Contains(body, "PHP_VERSION 8.5.14") || !strings.Contains(body, "deploy refused") {
		t.Errorf("audit: %s", body)
	}

	// Offline: the last state stays.
	wd.Close()
	p.poll.poll(t.Context(), s)
	if _, body = b.do("GET", "/api/fleet", nil); !strings.Contains(body, `"online":false`) || !strings.Contains(body, `"project":"shop"`) {
		t.Errorf("offline: %s", body)
	}
	if c, _ := b.do("DELETE", "/api/servers/1", nil); c != 200 {
		t.Errorf("delete: %d", c)
	}
	p.poll.poll(t.Context(), s) // a late poll must not bring it back
	if sn, _ := p.st.snapshots(); len(sn) != 0 {
		t.Errorf("snapshots left: %v", sn)
	}
	b.do("POST", "/api/logout", nil)
	if c, _ := b.do("GET", "/api/fleet", nil); c != 401 {
		t.Errorf("after logout: %d", c)
	}
}

func TestAgents(t *testing.T) {
	wd, got := fakeWatchdog(t)
	// A log longer than what agents get back.
	long := strings.Repeat("è", logTail)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/stream") {
			b, _ := json.Marshal(api.LogEvent{Text: long + "THE END"})
			fmt.Fprintf(w, "event: log\ndata: %s\n\nevent: end\ndata: {}\n\n", b)
			return
		}
		wd.Config.Handler.ServeHTTP(w, r)
	}))
	defer front.Close()
	p, b := newPanel(t, Config{AnyHost: true, Password: password})
	if c, _ := b.do("POST", "/api/tokens", map[string]any{"name": "x"}); c != 401 {
		t.Errorf("token without login: %d", c)
	}
	b.do("POST", "/api/login", map[string]string{"password": password})
	id, err := p.st.putServer("shop", front.URL, wdKey)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := p.st.server(id)
	p.poll.poll(t.Context(), s)

	create := func(name string, actions bool) string {
		c, body := b.do("POST", "/api/tokens", map[string]any{"name": name, "actions": actions})
		var out struct{ Token string }
		json.Unmarshal([]byte(body), &out)
		if c != 201 || !strings.HasPrefix(out.Token, tokenPrefix) {
			t.Fatalf("create token: %d %s", c, body)
		}
		return out.Token
	}
	reader, writer := create("reader", false), create("writer", true)
	if _, body := b.do("GET", "/api/tokens", nil); strings.Contains(body, reader) || !strings.Contains(body, `"reader"`) {
		t.Errorf("tokens: %s", body)
	}

	connect := func(token string) (*mcpclient.Client, error) {
		c, err := mcpclient.NewStreamableHttpClient(b.base+"/mcp", transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer " + token}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if err := c.Start(t.Context()); err != nil {
			return nil, err
		}
		_, err = c.Initialize(t.Context(), mcp.InitializeRequest{Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION, ClientInfo: mcp.Implementation{Name: "test", Version: "1"}}})
		return c, err
	}
	use := func(c *mcpclient.Client, tool string, args map[string]any) (string, bool) {
		t.Helper()
		r, err := c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: tool, Arguments: args}})
		if err != nil {
			return err.Error(), true
		}
		text := r.Content[0].(mcp.TextContent).Text
		if strings.Contains(text, wdKey) {
			t.Errorf("%s leaks the watchdog key", tool)
		}
		return text, r.IsError
	}
	for _, bad := range []string{"", "nope", wdKey} {
		if c, _ := b.do("POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, "Authorization", "Bearer "+bad); c != 401 {
			t.Errorf("token %q: %d", bad, c)
		}
	}
	// The browser session opens nothing here, and a token opens only /mcp.
	if c, _ := b.do("POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); c != 401 {
		t.Errorf("session on /mcp: %d", c)
	}
	anon := browser{t, &http.Client{}, b.base}
	if c, _ := anon.do("GET", "/api/fleet", nil, "Authorization", "Bearer "+writer); c != 401 {
		t.Errorf("token on /api: %d", c)
	}

	ro, err := connect(reader)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := ro.ListTools(t.Context(), mcp.ListToolsRequest{})
	if err != nil || len(tools.Tools) != 4 {
		t.Errorf("read-only tools: %v %v", tools, err)
	}
	if text, bad := use(ro, "list_apps", nil); bad || !strings.Contains(text, `"name":"shop"`) || !strings.Contains(text, `"online":true`) {
		t.Errorf("list_apps: %s", text)
	}
	if text, bad := use(ro, "get_app", map[string]any{"app_id": id}); bad || !strings.Contains(text, `"project":"shop"`) {
		t.Errorf("get_app: %s", text)
	}
	if text, bad := use(ro, "get_app", map[string]any{"app_id": 99}); !bad {
		t.Errorf("unknown app: %s", text)
	}
	if text, bad := use(ro, "check_updates", map[string]any{"app_id": id}); bad {
		t.Errorf("check_updates: %s", text)
	}
	if text, bad := use(ro, "run_action", map[string]any{"app_id": id, "action": "patch"}); !bad || len(*got) != 0 {
		t.Errorf("read-only token ran an action: %s", text)
	}
	text, bad := use(ro, "get_job", map[string]any{"app_id": id, "job_id": "20260101-000000-aaaaaa", "wait_seconds": 5})
	if bad || !strings.Contains(text, "THE END") || !strings.Contains(text, `"status":"ok"`) || len(text) > logTail+1000 {
		t.Errorf("get_job: %d bytes", len(text))
	}
	if text, bad := use(ro, "get_job", map[string]any{"app_id": id, "job_id": "../info"}); !bad {
		t.Errorf("bad job id: %s", text)
	}

	rw, err := connect(writer)
	if err != nil {
		t.Fatal(err)
	}
	if text, bad := use(rw, "run_action", map[string]any{"app_id": id, "action": "patch"}); bad || !strings.Contains(text, `"status":"running"`) {
		t.Errorf("patch: %s", text)
	}
	if text, bad := use(rw, "run_action", map[string]any{"app_id": id, "action": "deploy"}); !bad || !strings.Contains(text, "another job is running") {
		t.Errorf("busy: %s", text)
	}
	if text, bad := use(rw, "run_action", map[string]any{"app_id": id, "action": "host-reboot"}); !bad || len(*got) != 2 {
		t.Errorf("reboot: %s", text)
	}
	if _, body := b.do("GET", "/api/audit", nil); !strings.Contains(body, `"source":"agent writer 127.0.0.1"`) {
		t.Errorf("audit: %s", body)
	}
	if c, _ := b.do("DELETE", "/api/tokens/2", nil); c != 200 {
		t.Errorf("revoke: %d", c)
	}
	if text, bad := use(rw, "list_apps", nil); !bad {
		t.Errorf("revoked token works: %s", text)
	}
}

func TestLoginThrottle(t *testing.T) {
	_, b := newPanel(t, Config{Password: password})
	for range 5 {
		if c, _ := b.do("POST", "/api/login", map[string]string{"password": "wrong"}); c != 403 {
			t.Fatalf("%d", c)
		}
	}
	b.do("POST", "/api/login", map[string]string{"password": "wrong"})
	if c, _ := b.do("POST", "/api/login", map[string]string{"password": password}); c != 429 {
		t.Errorf("after failures: %d, want 429", c)
	}
}

func TestSecretLifecycle(t *testing.T) {
	dir := t.TempDir()
	open := func(secret string) (*store, error) { return openStore(dir, secret) }
	s, err := open("")
	if err != nil {
		t.Fatal(err)
	}
	s.putServer("a", "http://100.64.0.1:9700", wdKey)
	s.db.Close()
	if s, err = open("one"); err != nil { // adds the secret: encrypts
		t.Fatal(err)
	}
	if v, err := s.server(1); err != nil || v.key != wdKey {
		t.Fatal(err)
	}
	s.db.Close()
	if b, _ := os.ReadFile(filepath.Join(dir, "panel.db")); len(b) == 0 {
		t.Fatal("no database")
	}
	for _, bad := range []string{"", "two"} {
		if _, err := open(bad); err == nil {
			t.Errorf("secret %q accepted", bad)
		}
	}
}

func TestParseDSN(t *testing.T) {
	if base, key, err := parseDSN(" dockwatch://100.101.102.103:9700#"+wdKey+"\n", false); err != nil || base != "http://100.101.102.103:9700" || key != wdKey {
		t.Errorf("%q %q %v", base, key, err)
	}
	for _, bad := range []string{"", "http://100.64.0.1:9700#" + wdKey, "dockwatch://100.64.0.1#" + wdKey, "dockwatch://100.64.0.1:9700",
		"dockwatch://203.0.113.5:9700#" + wdKey, "dockwatch://example.com:9700#" + wdKey, "dockwatch://127.0.0.1:9700#" + wdKey,
		"dockwatch://u@100.64.0.1:9700#" + wdKey, "dockwatch://100.64.0.1:9700/x#" + wdKey} {
		if _, _, err := parseDSN(bad, false); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestProbeOnlyPublic(t *testing.T) {
	p := newPoller(nil, nil)
	var dialed []string
	p.dial = func(a string) bool { dialed = append(dialed, a); return false }
	p.probe([]string{"127.0.0.1", "10.1.1.1", "100.64.0.1", "169.254.169.254", "203.0.113.5", "x"}, 9700)
	if !slices.Equal(dialed, []string{"203.0.113.5:9700"}) {
		t.Errorf("dialed %v", dialed)
	}
}

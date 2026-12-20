package watchdog

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// docker is a minimal Docker Engine API client. It only inspects, reads logs
// and execs fixed probes: everything that changes the stack goes through dock.
type docker struct{ http *http.Client }

func newDocker(sock string) *docker {
	return &docker{&http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", sock)
		},
	}}}
}

func (d *docker) do(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	u := "http://docker" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return nil, fmt.Errorf("docker %s %s: %s: %s", method, path, res.Status, strings.TrimSpace(string(msg)))
	}
	return res, nil
}

func (d *docker) json(ctx context.Context, method, path string, q url.Values, body, out any) error {
	res, err := d.do(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return json.NewDecoder(res.Body).Decode(out)
}

type containerInspect struct {
	ID    string `json:"Id"`
	Name  string
	Image string
	State struct {
		Status    string
		Running   bool
		StartedAt string
		Health    *struct{ Status string }
	}
	Config struct {
		Image  string
		Tty    bool
		Labels map[string]string
	}
}

func (c *containerInspect) service() string { return c.Config.Labels["com.docker.compose.service"] }

type imageInspect struct {
	ID           string `json:"Id"`
	RepoDigests  []string
	Created      string
	Architecture string
	Variant      string
	RootFS       struct{ Layers []string }
}

// project lists the containers of one compose project.
func (d *docker) project(ctx context.Context, project string) ([]containerInspect, error) {
	f, _ := json.Marshal(map[string][]string{"label": {"com.docker.compose.project=" + project}})
	var list []struct {
		ID     string `json:"Id"`
		Labels map[string]string
	}
	if err := d.json(ctx, "GET", "/containers/json", url.Values{"all": {"1"}, "filters": {string(f)}}, nil, &list); err != nil {
		return nil, err
	}
	out := make([]containerInspect, 0, len(list))
	for _, c := range list {
		if c.Labels["com.docker.compose.oneoff"] == "True" {
			continue
		}
		var ci containerInspect
		// Gone between the two calls: skip it.
		if d.json(ctx, "GET", "/containers/"+c.ID+"/json", nil, nil, &ci) == nil {
			out = append(out, ci)
		}
	}
	return out, nil
}

func (d *docker) image(ctx context.Context, id string) (imageInspect, error) {
	var im imageInspect
	err := d.json(ctx, "GET", "/images/"+id+"/json", nil, nil, &im)
	return im, err
}

func (d *docker) version(ctx context.Context) string {
	var v struct{ Version string }
	if d.json(ctx, "GET", "/version", nil, nil, &v) != nil {
		return ""
	}
	return v.Version
}

// exec runs a fixed command in a container. Returns stdout, stderr, exit code.
func (d *docker) exec(ctx context.Context, id, user string, cmd ...string) (string, string, int, error) {
	var ex struct {
		ID string `json:"Id"`
	}
	err := d.json(ctx, "POST", "/containers/"+id+"/exec", nil, map[string]any{
		"AttachStdout": true, "AttachStderr": true, "User": user, "Cmd": cmd,
		"Env": []string{"LC_ALL=C", "NO_COLOR=1"},
	}, &ex)
	if err != nil {
		return "", "", -1, err
	}
	res, err := d.do(ctx, "POST", "/exec/"+ex.ID+"/start", nil, map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return "", "", -1, err
	}
	defer res.Body.Close()
	var stdout, stderr bytes.Buffer
	if err := demux(io.LimitReader(res.Body, 16<<20), &stdout, &stderr); err != nil {
		return "", "", -1, err
	}
	var st struct{ ExitCode int }
	if err := d.json(ctx, "GET", "/exec/"+ex.ID+"/json", nil, nil, &st); err != nil {
		return "", "", -1, err
	}
	return stdout.String(), stderr.String(), st.ExitCode, nil
}

// logs calls line for every log line until the stream or ctx ends.
func (d *docker) logs(ctx context.Context, c containerInspect, tail int, follow bool, line func(string) error) error {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {fmt.Sprint(tail)}}
	if follow {
		q.Set("follow", "1")
	}
	res, err := d.do(ctx, "GET", "/containers/"+c.ID+"/logs", q, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var rd io.Reader = res.Body
	if !c.Config.Tty {
		pr, pw := io.Pipe()
		defer pr.Close()
		go func() { pw.CloseWithError(demux(res.Body, pw, pw)) }()
		rd = pr
	}
	br := bufio.NewReaderSize(rd, 64<<10)
	for {
		s, err := br.ReadSlice('\n')
		if len(s) > 0 {
			if e := line(strings.TrimRight(strings.ToValidUTF8(string(s), "\uFFFD"), "\r\n")); e != nil {
				return e
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil && err != bufio.ErrBufferFull {
			return err
		}
	}
}

// demux splits Docker's multiplexed stream: 8-byte header (stream, size) + data.
func demux(r io.Reader, stdout, stderr io.Writer) error {
	var h [8]byte
	for {
		if _, err := io.ReadFull(r, h[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil
			}
			return err
		}
		w := stdout
		if h[0] == 2 {
			w = stderr
		}
		if _, err := io.CopyN(w, r, int64(binary.BigEndian.Uint32(h[4:]))); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

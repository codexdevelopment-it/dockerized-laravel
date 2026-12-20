package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/api"
	"github.com/Murkrow02/dockerized-laravel/fleet/internal/tailnet"
)

// client talks to the watchdogs. Keys never leave the panel's backend.
type client struct{ http *http.Client }

func newClient() *client {
	return &client{&http.Client{
		Transport: &http.Transport{
			// No proxy from the environment: it would see the keys.
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			ResponseHeaderTimeout: 60 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// parseDSN reads "dockwatch://host:port#key". The API is plain HTTP inside
// WireGuard, so only tailnet addresses are accepted: anywhere else the key
// would travel in clear. anyHost lifts that for local trials.
func parseDSN(dsn string, anyHost bool) (base, key string, err error) {
	u, err := url.Parse(strings.TrimSpace(dsn))
	if err != nil || u.Scheme != "dockwatch" || u.Port() == "" || len(u.Fragment) < 32 ||
		u.User != nil || u.RawQuery != "" || (u.Path != "" && u.Path != "/") {
		return "", "", errors.New("expected the string printed by ./dock watchdog info (dockwatch://100.x.y.z:9700#key)")
	}
	ip, ipErr := netip.ParseAddr(u.Hostname())
	inTailnet := ipErr == nil && tailnet.Contains(ip)
	if !inTailnet && !anyHost {
		return "", "", fmt.Errorf("%s is not a Tailscale address", u.Hostname())
	}
	return "http://" + u.Host, u.Fragment, nil
}

// apiError carries the watchdog's status code and message.
type apiError struct {
	code int
	msg  string
}

func (e *apiError) Error() string { return e.msg }

func (c *client) do(ctx context.Context, s server, method, path string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.URL+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		var e api.Error
		json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&e)
		if e.Error == "" {
			e.Error = "watchdog answered " + res.Status
		}
		return nil, &apiError{res.StatusCode, e.Error}
	}
	return res, nil
}

func (c *client) json(ctx context.Context, s server, method, path string, body, out any) error {
	res, err := c.do(ctx, s, method, path, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(out)
}

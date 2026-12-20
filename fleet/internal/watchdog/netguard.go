package watchdog

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/tailnet"
)

// CheckBind refuses any address that is not a tailnet or loopback one, so a
// wrong WATCHDOG_BIND can never publish the API on the internet.
func CheckBind(bind string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(bind)
	if err != nil {
		return ip, fmt.Errorf("bind address %q is not an IP", bind)
	}
	if !ip.IsLoopback() && !tailnet.Contains(ip) {
		return ip, fmt.Errorf("refusing to bind %s: not a Tailscale (100.64.0.0/10) or loopback address", ip)
	}
	return ip, nil
}

func isLocalAddr(ip netip.Addr) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Unmap() == ip.Unmap() {
			return true
		}
	}
	return false
}

// WaitLocalAddr waits for ip to show up on an interface: at boot Docker may
// start before tailscaled. It never listens before that.
func WaitLocalAddr(ctx context.Context, ip netip.Addr, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for logged := false; !isLocalAddr(ip); logged = true {
		if time.Now().After(deadline) {
			return fmt.Errorf("%s is not assigned to any local interface (is Tailscale up?)", ip)
		}
		if !logged {
			log.Printf("waiting for %s to appear on a local interface", ip)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

// AllowedSource: tailnet peers when bound to the tailnet, loopback when bound
// to loopback. Other containers (bridge addresses) are always refused.
func AllowedSource(bind, src netip.Addr) bool {
	if bind.IsLoopback() {
		return src.Unmap().IsLoopback()
	}
	return tailnet.Contains(src)
}

// guardListener drops connections from sources outside the tailnet before a
// single byte is read from them.
type guardListener struct {
	net.Listener
	bind    netip.Addr
	mu      sync.Mutex
	lastLog time.Time
}

func NewGuardListener(l net.Listener, bind netip.Addr) net.Listener {
	return &guardListener{Listener: l, bind: bind}
}

func (g *guardListener) Accept() (net.Conn, error) {
	for {
		c, err := g.Listener.Accept()
		if err != nil {
			return nil, err
		}
		src, err := netip.ParseAddrPort(c.RemoteAddr().String())
		if err == nil && AllowedSource(g.bind, src.Addr()) {
			return c, nil
		}
		c.Close()
		g.mu.Lock()
		if time.Since(g.lastLog) > time.Minute {
			g.lastLog = time.Now()
			log.Printf("refused connection from %s (outside the tailnet)", c.RemoteAddr())
		}
		g.mu.Unlock()
	}
}

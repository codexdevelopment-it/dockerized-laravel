package panel

import (
	"context"
	"log"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/api"
	"github.com/Murkrow02/dockerized-laravel/fleet/internal/tailnet"
)

const (
	pollEvery   = 30 * time.Second
	probeEvery  = 10 * time.Minute
	followEvery = 4 * time.Second
)

// poller keeps the snapshots fresh. Watchdogs check for updates on their own
// every six hours: reading their cached report is cheap.
type poller struct {
	st    *store
	cl    *client
	mu    sync.Mutex
	locks map[int64]*sync.Mutex
	dial  func(addr string) bool
}

func newPoller(st *store, cl *client) *poller {
	return &poller{st: st, cl: cl, locks: map[int64]*sync.Mutex{}, dial: func(addr string) bool {
		c, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err == nil {
			c.Close()
		}
		return err == nil
	}}
}

func (p *poller) run(ctx context.Context) {
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	for {
		servers, err := p.st.servers()
		if err != nil {
			log.Printf("poll: %v", err)
		}
		var wg sync.WaitGroup
		for _, s := range servers {
			wg.Go(func() { p.poll(ctx, s) })
		}
		wg.Wait()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// follow keeps the running jobs current between two polls: the UI shows their
// step, and the result as soon as it is there.
func (p *poller) follow(ctx context.Context) {
	t := time.NewTicker(followEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		running, err := p.st.runningJobs()
		if err != nil || len(running) == 0 {
			continue
		}
		servers, err := p.st.servers()
		if err != nil {
			continue
		}
		var wg sync.WaitGroup
		for _, s := range servers {
			if j, ok := running[s.ID]; ok {
				wg.Go(func() { p.followJob(ctx, s, j.ID) })
			}
		}
		wg.Wait()
	}
}

func (p *poller) followJob(ctx context.Context, s server, id string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var j api.Job
	// An error is expected while a job replaces the watchdog: poll reports it.
	if p.cl.json(ctx, s, "GET", "/v1/jobs/"+id, nil, &j) != nil || j.ID != id {
		return
	}
	if err := p.st.saveJobs(s.ID, j); err != nil {
		log.Printf("follow %s: %v", s.Name, err)
	}
	if j.Status != api.JobRunning {
		go p.poll(context.WithoutCancel(ctx), s)
	}
}

func (p *poller) lock(id int64) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.locks[id] == nil {
		p.locks[id] = &sync.Mutex{}
	}
	return p.locks[id]
}

// poll refreshes one server. On failure the previous data stays, marked offline.
func (p *poller) poll(ctx context.Context, s server) {
	l := p.lock(s.ID)
	l.Lock()
	defer l.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	sn, err := p.st.snapshot(s.ID)
	if err != nil {
		log.Printf("poll %s: %v", s.Name, err)
		return
	}
	fresh, jobs, err := p.fetch(ctx, s)
	if err != nil {
		sn.Online, sn.Error = false, err.Error()
	} else {
		now := time.Now().UTC()
		fresh.Online, fresh.SeenAt, fresh.Exposed, fresh.ProbedAt = true, &now, sn.Exposed, sn.ProbedAt
		sn = fresh
		if err := p.st.saveJobs(s.ID, jobs...); err != nil {
			log.Printf("poll %s: %v", s.Name, err)
		}
	}
	if sn.Exposed == nil {
		sn.Exposed = []string{}
	}
	p.save(s, sn)
	// After saving: on a closed port every address takes the full timeout.
	if sn.Info != nil && sn.Host != nil && (sn.ProbedAt == nil || time.Since(*sn.ProbedAt) > probeEvery) {
		sn.Exposed = p.probe(sn.Host.PublicIPs, sn.Info.Port)
		now := time.Now().UTC()
		sn.ProbedAt = &now
		p.save(s, sn)
	}
}

func (p *poller) save(s server, sn snapshot) {
	if err := p.st.saveSnapshot(s.ID, sn); err != nil {
		log.Printf("poll %s: %v", s.Name, err)
	}
}

func (p *poller) fetch(ctx context.Context, s server) (snapshot, []api.Job, error) {
	var sn snapshot
	var jobs []api.Job
	for path, out := range map[string]any{"/v1/info": &sn.Info, "/v1/stack": &sn.Stack, "/v1/host": &sn.Host,
		"/v1/updates": &sn.Updates, "/v1/jobs": &jobs} {
		if err := p.cl.json(ctx, s, "GET", path, nil, out); err != nil {
			return sn, nil, err
		}
	}
	return sn, jobs, nil
}

// probe connects to the watchdog port on the host's public addresses: any
// answer means it is exposed. Meaningful only from outside that host.
func (p *poller) probe(ips []string, port int) []string {
	out := []string{}
	for i, ip := range ips {
		a, err := netip.ParseAddr(ip)
		if err != nil || !tailnet.Public(a) || i >= 8 {
			continue
		}
		addr := net.JoinHostPort(ip, strconv.Itoa(port))
		if p.dial(addr) {
			out = append(out, addr)
		}
	}
	return out
}

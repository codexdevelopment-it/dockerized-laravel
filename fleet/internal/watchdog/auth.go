package watchdog

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	minKeyLen        = 32
	freeFailures     = 5
	maxBackoff       = 5 * time.Minute
	maxTrackedSource = 1024
)

// auth checks the bearer key. The key file is read on every request, so
// `dock watchdog rotate-key` takes effect without a restart.
type auth struct {
	keyFile string
	mu      sync.Mutex
	fails   map[string]*failure
	now     func() time.Time
}

type failure struct {
	count int
	until time.Time
}

func newAuth(keyFile string) *auth {
	return &auth{keyFile: keyFile, fails: map[string]*failure{}, now: time.Now}
}

func readKey(file string) string {
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	key := strings.TrimSpace(string(b))
	if len(key) < minKeyLen {
		return ""
	}
	return key
}

func (a *auth) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		src, _, _ := net.SplitHostPort(r.RemoteAddr)
		if wait := a.blockedFor(src); wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			writeError(w, http.StatusTooManyRequests, "too many failed attempts")
			return
		}
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		want := readKey(a.keyFile)
		// Hash first: constant time whatever the length of the guess.
		g, k := sha256.Sum256([]byte(got)), sha256.Sum256([]byte(want))
		if !ok || want == "" || subtle.ConstantTimeCompare(g[:], k[:]) != 1 {
			a.failed(src)
			writeError(w, http.StatusUnauthorized, "missing or wrong key")
			return
		}
		a.mu.Lock()
		delete(a.fails, src)
		a.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

func (a *auth) blockedFor(src string) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if f := a.fails[src]; f != nil {
		return f.until.Sub(a.now())
	}
	return 0
}

func (a *auth) failed(src string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.fails[src]
	if f == nil {
		if len(a.fails) >= maxTrackedSource {
			clear(a.fails)
		}
		f = &failure{}
		a.fails[src] = f
	}
	f.count++
	if n := f.count - freeFailures; n >= 0 {
		f.until = a.now().Add(min(time.Second<<min(n, 10), maxBackoff))
	}
}

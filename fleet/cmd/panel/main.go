// The fleet panel: one view of every stack's watchdog. See fleet/README.md.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/panel"
)

// version is set at build time (-ldflags -X main.version=...).
var version = "dev"

func main() {
	health := flag.Bool("healthcheck", false, "check a running panel and exit")
	flag.Parse()
	log.SetFlags(0)
	if err := run(*health); err != nil {
		log.Fatal(err)
	}
}

func run(health bool) error {
	addr := cmp.Or(os.Getenv("PANEL_LISTEN"), "127.0.0.1:8090")
	if health {
		res, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + addr + "/healthz")
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return errors.New(res.Status)
		}
		return nil
	}
	p, err := panel.New(panel.Config{
		Version: version, DataDir: cmp.Or(os.Getenv("PANEL_DATA"), "/data"), Password: os.Getenv("PANEL_PASSWORD"),
		Secret: os.Getenv("PANEL_SECRET"), AnyHost: os.Getenv("PANEL_ALLOW_ANY_HOST") == "true",
	})
	if err != nil {
		return fmt.Errorf("panel: %w", err)
	}
	defer p.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go p.Run(ctx)
	hs := &http.Server{Addr: addr, Handler: p.Handler(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 32 << 10}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if hs.Shutdown(c) != nil {
			hs.Close()
		}
	}()
	log.Printf("panel %s on http://%s", version, addr)
	if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

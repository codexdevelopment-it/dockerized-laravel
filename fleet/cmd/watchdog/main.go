// The watchdog runs next to a production stack and lets the fleet panel
// inspect and patch it over Tailscale. Its key is equivalent to root on the
// host: see fleet/README.md.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/watchdog"
)

// version is set at build time (-ldflags -X main.version=...).
var version = "dev"

func main() {
	execMode := flag.String("exec", "host", "host (nsenter + systemd-run) or direct (child processes, loopback only, for tests)")
	health := flag.Bool("healthcheck", false, "check a running watchdog and exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	log.SetFlags(0)

	if *showVersion {
		fmt.Println(version)
		return
	}
	if err := run(*execMode, *health); err != nil {
		log.Fatal(err)
	}
}

func run(execMode string, health bool) error {
	ip, err := watchdog.CheckBind(os.Getenv("DOCK_WATCHDOG_BIND"))
	if err != nil {
		return err
	}
	port, err := strconv.ParseUint(cmp.Or(os.Getenv("WATCHDOG_PORT"), "9700"), 10, 16)
	if err != nil || port == 0 {
		return errors.New("WATCHDOG_PORT is not a port")
	}
	addr := netip.AddrPortFrom(ip, uint16(port))
	if health {
		res, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + addr.String() + "/healthz")
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return errors.New(res.Status)
		}
		return nil
	}
	if execMode != "host" && execMode != "direct" {
		return fmt.Errorf("unknown --exec=%s", execMode)
	}
	if execMode == "direct" && !ip.IsLoopback() {
		return errors.New("--exec=direct is only allowed on a loopback address")
	}

	uid, err1 := strconv.Atoi(cmp.Or(os.Getenv("DOCK_HOST_UID"), strconv.Itoa(os.Getuid())))
	gid, err2 := strconv.Atoi(cmp.Or(os.Getenv("DOCK_HOST_GID"), strconv.Itoa(os.Getgid())))
	if err := errors.Join(err1, err2); err != nil {
		return fmt.Errorf("DOCK_HOST_UID / DOCK_HOST_GID: %w", err)
	}
	srv, err := watchdog.New(watchdog.Config{
		Version: version, Project: os.Getenv("CONTAINER_NAME"), ProjectRoot: os.Getenv("DOCK_PROJECT_ROOT"),
		EnvFile: os.Getenv("DOCK_ENV_FILE"), Env: os.Getenv("DOCK_ENV"), ServerKind: os.Getenv("SERVER"),
		DBDriver: os.Getenv("DB_DRIVER"), DockRepo: cmp.Or(os.Getenv("DOCK_REPO"), "Murkrow02/dockerized-laravel"),
		Port: int(port), KeyFile: cmp.Or(os.Getenv("WATCHDOG_KEY_FILE"), "/run/dock/watchdog.key"),
		DockerSock: cmp.Or(os.Getenv("DOCKER_SOCK"), "/var/run/docker.sock"), UID: uid, GID: gid,
		Direct: execMode == "direct",
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := watchdog.WaitLocalAddr(ctx, ip, 2*time.Minute); err != nil {
		return err
	}
	l, err := net.Listen("tcp", addr.String())
	if err != nil {
		return err
	}
	hs := &http.Server{
		Handler: srv.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 16 << 10,
	}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if hs.Shutdown(c) != nil {
			hs.Close()
		}
	}()
	log.Printf("watchdog %s for %s on %s", version, os.Getenv("CONTAINER_NAME"), addr)
	if err := hs.Serve(watchdog.NewGuardListener(l, ip)); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

# Fleet: watchdog + panel

One view of every production stack deployed with `dock`: versions (PHP, FrankenPHP, database, images, host
OS), pending updates, and buttons to patch, deploy, restart and upgrade the host, with live logs.

```text
browser ──login──> panel (Go, SQLite in /data) ──tailnet, key──> watchdog (Go) ──> host: ./dock, apt
                                                                     └── docker.sock (inspect, logs, version probes)
```

- **watchdog**: small container that `dock` starts with every production stack (`docker/compose/watchdog.yml`).
- **panel**: one instance, run from this folder. Nothing in `fleet/` is copied into projects.

## Security model

To run `./dock` and `apt` on the host, the watchdog is privileged and shares the host's pid namespace.
**Its key is equivalent to root on the server.** What keeps it safe:

1. `dock` starts it only when the server has a Tailscale address; the process refuses to bind anything that is
   not in `100.64.0.0/10` (or loopback), whatever the configuration says.
2. Connections from outside the tailnet are closed before authentication. That includes the other containers of
   the same host: a compromised app can't reach it.
3. Every request needs the key (32 random bytes, constant-time comparison, backoff after 5 failures). It lives in
   `.git/dock/watchdog.key` (0600), never in `.env`, argv, images or container environments.
4. There is no free-form command: only the actions below, with validated parameters.
5. The panel tries the watchdog's port on the server's public addresses and warns if it answers. (Pointless when
   the panel runs on that same server. Only addresses on the host's own interfaces are known: not 1:1 NAT ones.)

The panel holds every key: whoever logs in controls all servers. Keep it on loopback or on the tailnet, and set
`PANEL_SECRET`. Restrict who can reach the watchdogs with Tailscale ACLs (TCP 9700-9799, from the panel only).

## Start the panel

```bash
cd fleet
cat > .env <<EOF
PANEL_SECRET=$(openssl rand -base64 32)
EOF
chmod 600 .env
docker compose up -d          # or: docker compose up -d --build, from source
docker compose logs panel     # setup code, asked once to choose the password
```

Open http://127.0.0.1:8090. The machine must be on the tailnet.

**On a server that also runs watched apps** use the host's network, or the watchdog of that server will refuse
the panel (it would come from a Docker bridge address):

```bash
docker compose -f compose.yml -f compose.host.yml up -d
```

To open the panel from other devices, publish it on the tailnet with HTTPS: `tailscale serve --bg 8090`.

| Variable | Default | Purpose |
|---|---|---|
| `PANEL_BIND`, `PANEL_PORT` | `127.0.0.1`, `8090` | Where the panel listens |
| `PANEL_SECRET` | - | Encrypts the watchdog keys in the database (AES-GCM). Keep a copy: without it they can't be read |
| `PANEL_PASSWORD` | - | Sets the password at startup, instead of the setup code. 12 to 72 bytes |
| `PANEL_ALLOW_ANY_HOST` | `false` | Accept watchdogs outside the tailnet. Local trials only: the key travels in clear |

Everything is in the `panel-data` volume. To move the panel, copy the volume and `PANEL_SECRET`.

## Add a server

On the server: Tailscale up, then `./dock deploy`. Then:

```bash
./dock watchdog info      # prints dockwatch://100.x.y.z:9700#key
```

Paste it in **Add server**. After `./dock watchdog rotate-key`, add the new string again: same address, new key.

## Actions

| Action | On the host |
|---|---|
| Deploy | `./dock deploy -y` |
| Update app | `./dock patch -y` with a `--set KEY=VERSION` for every pending version, in one build. The app stays online while it builds |
| Patch | `./dock patch -y` (panel with a watchdog older than 0.4.0) |
| `set-version` (agents) | `./dock patch -y --set KEY=VERSION`, same release line only |
| Update Laravel | `./dock composer-fix --laravel --merge -y`: Laravel and what it needs, no new major versions, merged into `BRANCH` once the image builds. The row then offers **Deploy** |
| Fix Composer | `./dock composer-fix -y`: pushes a branch with a new `composer.lock`, the app stays as it is |
| Restart | `./dock restart` |
| Upgrade packages | `apt-get update && apt-get upgrade` as root, edited config files kept |
| Reboot | `systemctl reboot`, after typing the hostname |
| Schedule reboot, Cancel reboot | `shutdown -r HH:MM` within 24 hours, `shutdown -c` |

Jobs are transient systemd units (`dock-job-<id>`) run as the owner of the checkout, or root for the host ones.
They are not children of the watchdog, so they go on when a deploy replaces it. Log and result are in
`.git/dock/watchdog/jobs/` (last 50). One job per project at a time; host actions also queue across the projects of a
server. Without systemd the watchdog is read-only. While a job runs, the panel shows its step and whether the app is
still online.

**Upgrade packages** asks for a reboot time, 03:00 at first and then the last one used: if the upgrade leaves the server
waiting for a reboot, it is scheduled for then. The time is the browser's, converted for the server. The host page shows a
scheduled reboot and can cancel it.

## AI agents (MCP)

The panel is also an MCP server (Streamable HTTP, `/mcp`), built with [mcp-go](https://github.com/mark3labs/mcp-go).
Create a token in **Agents**, then for example:

```bash
claude mcp add --transport http dock-fleet http://100.x.y.z:8090/mcp --header "Authorization: Bearer dockmcp_..."
```

| Tool | Token | Purpose |
|---|---|---|
| `list_apps`, `get_app` | any | Health, versions, pending updates, host, last jobs |
| `check_updates` | any | Look for updates again |
| `get_job` | any | Status and end of the log, can wait up to 50 s |
| `run_action` | with actions | `deploy`, `patch`, `restart`, `set-version`, `update`, `laravel-update`, `composer-fix`, `host-upgrade` |

The agent never sees a watchdog key. Rebooting is left to people. Every action is in **Activity** with the token's name.
A token reaches every server in the panel: prefer read-only ones, and keep the client's confirmation on for `run_action`.
The machine running the agent must be on the tailnet.

## Update checks

Every 6 hours, or with **Check for updates**:

- **Outdated image**: the tag now points to another digest. For the app image, whose base digest is unknown, its first
  layers are compared with those of the current base image.
- **Newer version**: tags of the same release line are part of **Update app**. Newer lines are listed apart, under **Nothing to do from here**, and never for
  databases and Meilisearch (data tied to the version).
- **OS packages** in each container. Fixable for the app image (Patch); third-party images need an upstream rebuild.
  Alpine doesn't say which are security fixes.
- **Laravel**: newer release of the same major version. **Update Laravel** needs dock 3.3.0 in the project.
- **Composer audit**: in its own section and not counted as a pending security update, because the fixes can bring new
  major versions and need testing. One row per package. **Fix Composer** needs dock 3.2.0 in the project and a git
  credential that can push. **dock**: newer toolkit, report only.
- **Host**: pending apt packages from the server's own lists, and reboot required.

## API

`Authorization: Bearer <key>`, JSON. `GET /healthz` is the only open route.

`GET /v1/info` · `GET /v1/stack` · `GET /v1/updates[?refresh=1]` · `GET /v1/host` ·
`GET /v1/logs/{service}[?follow=1&tail=N]` (SSE) · `GET|POST /v1/jobs` · `GET /v1/jobs/{id}` ·
`GET /v1/jobs/{id}/stream[?offset=N]` (SSE). `/v1/exec` and `/v1/db` are reserved and answer 501.

## Development

```bash
make fleet                 # from the repo root: gofmt, go vet, go test in a container
```

To try a watchdog without Linux or Tailscale, run it on loopback with jobs as child processes (host actions are
disabled in this mode):

```bash
DOCK_WATCHDOG_BIND=127.0.0.1 WATCHDOG_PORT=9700 CONTAINER_NAME=myapp DOCK_ENV=production SERVER=nginx \
DOCK_PROJECT_ROOT=/path/to/myapp DOCK_ENV_FILE=/path/to/myapp/.env \
WATCHDOG_KEY_FILE=/path/to/myapp/.git/dock/watchdog.key go run ./cmd/watchdog --exec=direct
```

Then start the panel with `PANEL_ALLOW_ANY_HOST=true` and add `dockwatch://host.docker.internal:9700#<key>`.

Release: update `WATCHDOG_DEFAULT_VERSION` in `scripts/lib/watchdog.sh`, the default in
`docker/compose/watchdog.yml` and `fleet/compose.yml`, then push a `fleet-vX.Y.Z` tag. After the first release, make both
GHCR packages public: servers pull them without credentials.

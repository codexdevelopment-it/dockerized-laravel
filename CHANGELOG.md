# Changelog

## Unreleased

### Changed

- Caddy serves `index.html` of folders in `public/` (e.g. a Flutter build in `public/app`), which returned 404.
  `dock update` doesn't touch existing Caddyfiles: change the line to `try_files {path} {path}/index.html /index.php?{query}`.
- Caddy: while a deploy replaces the app container, requests wait up to 45 seconds for the new one instead of failing with
  502. Existing Caddyfiles need the `lb_try_duration`, `lb_try_interval` and `dial_timeout` lines in `php_fastcgi`, then
  `docker restart <CONTAINER_NAME>-caddy`.
- Compiled PHP extensions are downloaded instead of compiled when the toolkit has published them for the exact PHP release
  (`ghcr.io/codexdevelopment-it/dock-php`, linux/amd64, newest release of PHP 8.2 to 8.5). Anything else compiles as before.
- Port checks use `ss` before `lsof`: without root, `lsof` doesn't see ports held by other users' processes.
- Container names no longer accept dots: Compose project names (`-p CONTAINER_NAME`) refuse them, so
  `./dock start` failed after a clean install.
- Versions: PHP 8.5.13, Composer 2.11.4, php-extension-installer 2.13.4, FrankenPHP 1.14.1, Node 26 LTS
  (was 24), Mailpit v1.35, Meilisearch v1.60 (index format is version-locked: dump/import, or pin
  `MEILISEARCH_VERSION=v1.54`), Gotenberg 9 (was 8: check the API of your PDF calls, or pin
  `GOTENBERG_VERSION=8`).
- Database defaults: MariaDB 11.8 LTS (was 11.4), PostgreSQL 18.7 (was 16.15), pgvector 0.8.7-pg18
  (was pg17). Data dirs are major-locked: **existing projects must pin their current version**
  (`MARIADB_VERSION=11.4`, `POSTGRES_VERSION=16.15`, `PGVECTOR_VERSION=0.8.7-pg17`) before
  `dock update`, or upgrade deliberately (MariaDB runs `mariadb-upgrade`; PostgreSQL needs dump/restore).
- PostgreSQL/pgvector set `PGDATA=/var/lib/postgresql/data`: images 18+ moved the default data dir and
  refuse to start with a bind mount on the old path otherwise.
- Every container runs with `security_opt: no-new-privileges:true` (no privilege gain through setuid
  binaries; dropping privileges, as supervisor and the DB entrypoints do, still works).
- OPcache: `max_accelerated_files` 20000 (was 10000, below the file count of Laravel + Filament),
  `interned_strings_buffer` 32M. JIT uses the `tracing` alias in staging/production and Octane (the old
  `1254` was already tracing; `1255` differed only in the optimisation level).

### Added

- **Watchdog and fleet panel.** Production stacks on a server with Tailscale start a small `watchdog` container
  (`docker/compose/watchdog.yml`): versions, pending updates and host state over an API that only listens on
  the Tailscale address and needs a key, plus a closed list of actions (deploy, patch, set a version, restart, host
  upgrade, reboot) run on the host as systemd units. The panel in `fleet/` (not copied into projects) shows all
  of them. `./dock watchdog status|info|rotate-key|logs`; `WATCHDOG`, `WATCHDOG_PORT`, `WATCHDOG_BIND`,
  `WATCHDOG_VERSION`; `doctor` section. Without Tailscale, or if the image can't be pulled, the stack starts
  without it and says so. The key is equivalent to root on the server.
- The fleet panel is an MCP server too (`/mcp`): AI agents can read the state of the apps and, with a token that allows
  it, run deploy, patch, restart, version changes and host upgrades. Tokens are created and revoked in **Agents**.
- Fleet panel: **Update app** applies newer versions, image builds and OS packages in one build (`./dock patch` takes several
  `--set`). The running job shows its step and whether the app is online; rows that need no action are collapsed.
- Fleet panel: **Upgrade packages** can reboot the host afterwards, only if needed, at a chosen time (03:00 by default);
  **Schedule reboot** and **Cancel reboot** on the host page.
- `./dock patch [--set KEY=VERSION]`: security updates without pulling code. Pulls newer builds of the service
  images, rebuilds the app on the current base image with the Debian packages upgraded (new `SECURITY_PATCH_STAMP`
  layer, kept by later deploys), restarts what changed. `--set` moves one image within its release line.
- `./dock composer-fix`: finds the Composer packages with known vulnerabilities, updates `composer.lock` within the
  constraints of `composer.json`, builds the image to check it and pushes a `security/composer-<date>` branch. The running
  app and `BRANCH` don't change. Also **Fix Composer** in the fleet panel and an action for agents. Needs write access to
  the repository from the server. The panel lists one row per vulnerable package, in a section of its own.
- `./dock composer-fix --laravel`, **Update Laravel** in the panel: only `laravel/framework` and the packages it needs,
  refused when it would bring a new major version. With `--merge`, which the panel uses, it goes straight into `BRANCH`
  (never forced, a new branch if origin refuses it) and the panel then offers **Deploy**.
- `./dock autodeploy`: continuous deployment from the host's cron. Every `AUTODEPLOY_INTERVAL` minutes
  (default 2) it fetches `origin/BRANCH` and runs `./dock deploy -y` when there are new commits.
  `enable [--every N]` checks that git can fetch without a terminal (no ssh-agent, as under cron) and
  installs the cron job; `disable`, `status`, `logs`, `run`. Failed deploys are not retried for the same
  commit; repeated problems are logged once. State and log live in `.git/dock/`. `./dock deploy` shows
  the command to enable it while it is off (`AUTODEPLOY=false` hides the hint); `doctor` reports it.
- `APT_PACKAGES` (extra Debian packages) and build hooks in `docker/config/build/`: `runtime.sh` runs as
  root in every app image (Python venvs, downloads, ...), `release.sh` in staging/production images with
  the code in place. They reach the build as the named context `dock-build` (compose
  `additional_contexts`, Compose ≥ 2.17), so `.dockerignore` can't hide them. `dock update` adds the
  default no-op scripts.
- `docker/compose/project.yml`: optional project-owned overrides, always merged last (a custom DB image,
  Redis persistence, extra volumes). The toolkit never ships it, so `dock update` keeps it.
- `docker/config/deploy-artisan.txt`: artisan commands `./dock deploy` runs after migrations and caches
  (e.g. `scout:sync-index-settings`), one per line; failures are warnings.
- `docker/config/post-deploy.sh`: optional project hook, run on the host as the last `./dock deploy` step
  (failure = warning). Shipped as `post-deploy.sh.example`. Its use is logged explicitly: deploy preview,
  step, final summary box, `doctor` (syntax + last run) and `autodeploy status`; last result in
  `.git/dock/post-deploy`.
- `APP_BIND` (e.g. `127.0.0.1`): publish the app port of `artisan`/`octane`/`nginx` on one interface
  only, for servers with a reverse proxy on the host. Unset keeps publishing on every interface.
- Deploys take a lock (`.git/dock/deploy.lock`): a manual deploy and an auto-deploy never overlap.
- Risky-setting warnings on `start`/`deploy`/`config` and in `doctor` (failures for the insecure
  ones): FastCGI, DB, Redis or phpMyAdmin published on a non-loopback `SERVICES_BIND`, `APP_DEBUG`,
  default/short `DB_PASSWORD`, `DB_USERNAME=root`, default `MEILISEARCH_KEY`, `MEILI_ENV`, default
  Soketi secret, Caddy without `DOMAIN`, localhost `APP_URL`, `MAIL_HOST=mailpit`, `LOG_LEVEL=debug`,
  `DB_PASSWORD` containing `${`. Printed once per deploy (not again after the re-exec).
- `STORAGE_MOUNT_PATH` / `DB_MOUNT_PATH` pointing at `/`, a system directory, `$HOME`, the project root
  or at each other are refused (deploy runs `chown -R` on the storage path).

- `./dock backups`: encrypted off-site DB backups on S3-compatible storage (AWS, DigitalOcean Spaces, R2,
  MinIO). `enable` asks for the missing `BACKUP_*` settings, saves them to `.env`, checks bucket access and
  installs a host cron job (`BACKUP_SCHEDULE`, default `0 3 * * *`); `disable`, `status`, `run`, `list`,
  `download`, `restore`, `prune` (`BACKUP_KEEP_DAYS`, default 30) and `logs`. Dumps are gzipped and
  encrypted with openssl (AES-256-CBC, PBKDF2-SHA256, 200k iterations); failed uploads wait in
  `backups/pending/` and are retried; runs are locked against overlap. The AWS CLI runs from
  `amazon/aws-cli` (no host install). `doctor` checks settings, the cron job and the last run.

- `PUBLISH_DB_PORT` / `PUBLISH_REDIS_PORT` (`true`/`false`). Default: published in local, **not** in
  staging/production (docker network only). Staging used to publish the DB and Redis was published
  everywhere; set `true` to keep that. Host ports now live in `docker/compose/ports/*.yml`, added by `build_compose_args` when enabled;
  `databases/*-local.yml` and `*-staging.yml` are gone (`dock update` removes them).

### Fixed

- Staging/production builds recompiled every PHP extension (several minutes) whenever the floating
  `mlocati/php-extension-installer:2` or `composer:2` tags moved, which happens several times a week.
  Both are now pinned (`PHP_EXT_INSTALLER_VERSION`, `COMPOSER_VERSION` build args in the Dockerfile),
  and composer is copied in after the extension layer.
- A code change no longer re-copies `vendor/` into the release image: vendor (minus the autoloader) is
  its own layer, cached while `composer.lock` is unchanged.
- `SERVER=octane` ignored `PHP_VERSION` for web requests: FrankenPHP's static binary embeds its own PHP
  (8.5 in 1.13.0) and extension set, while artisan, queues and the scheduler used `PHP_VERSION`. Octane
  images are now built on `dunglas/frankenphp:<FRANKENPHP_VERSION>-php<PHP_VERSION>-trixie`, so server
  and CLI share one PHP and the toolkit's extensions; the `/etc/frankenphp/php.d` ini mounts are gone.
- Staging/production builds failed with "Please provide a valid cache path" when a project's
  `.dockerignore` excluded `storage/framework/views` itself: the builder creates the framework dirs.
- Staging/production builds failed for apps with composer `path` repositories (e.g. Nova's
  `./nova-components/*`): the dependency layer ran before the code was copied. That layer is now best
  effort; the install after `COPY . .` completes it.
- The terminal cursor stayed hidden when a step of `start`, `restart` or `deploy` failed.
- `db:dump` printed its result twice; the migration count of `deploy` included "Creating migration table".
- `./dock db`, `db:dump`, `db:restore`: the DB password was passed as `docker exec -e VAR=value`, visible
  in the host's process list. It now reaches docker through the environment.
- nginx passed every `*.php` under `public/` to php-fpm, so an uploaded `.php` reachable through
  `public/storage` could be executed. Only `/index.php` runs now (like the Caddyfile). `docker/config`
  is yours: existing projects should copy the change from `docker/config/nginx/default.conf`.
- nginx static asset responses lost the security headers (`add_header` in a location drops the
  server-level ones).
- The installer's `.env.backup-*` (secrets) was world-readable when `.env` was and not git-ignored: now
  `chmod 600` and added to `.gitignore`.
- `.dockerignore` excludes all of `storage/app/*` (it only excluded `storage/app/public`), so private
  uploads on the host are no longer copied into staging/production images. Existing projects: replace
  `storage/app/public/*` with `storage/app/*` in `.dockerignore`.
- `BACKUP_SCHEDULE` fields are restricted to cron characters, and paths written into crontab lines
  (project root, `-e` env file) are checked for `'` and `%`.

- **Staging builds failed** at `composer install` with exit code 1 and no output:
  `NO_DEV=$([ "$BUILD_ENV" = "production" ] && echo --no-dev)` takes the exit status of the failed test
  when `BUILD_ENV` is not `production`, so `&&` skipped composer. Now `|| true`. CI builds the `staging`
  target too.

### Changed

- The app image ships the `pgsql` extension next to `pdo_pgsql` (ext-pgsql, `pg_*` functions).
- `deploy` preview: risky settings are listed in a "Warnings" section next to the confirmation (not above
  the header); the URL is `APP_URL` in staging/production; `--skip-pull` shows the deployed commit and
  says the working tree is deployed as-is (uncommitted tracked changes included) instead of "no new
  commits"; the new-migrations hint doesn't suggest `--backup` when it was passed.
- `deploy` final box shows the release (`abc1234 → def5678 (3 commits)`) and turns yellow ("Deployed
  with warnings") when a cache step failed.
- `restart` runs the pre-flight checks and rejects unknown options.

- The `.env` template lists every image pin on its own line with its default (`PHP_VERSION`,
  `NODE_VERSION`, `FRANKENPHP_VERSION`, `MARIADB_VERSION`, `POSTGRES_VERSION`, `PGVECTOR_VERSION`,
  `NGINX_VERSION`, `CADDY_VERSION`, `REDIS_VERSION`, `MAILPIT_VERSION`, `MEILISEARCH_VERSION`,
  `PHPMYADMIN_VERSION`, `SOKETI_VERSION`, `GOTENBERG_VERSION`), so a project pins one by uncommenting
  it. The compose defaults are unchanged.

## 3.0.0 — 2026-10-05

### Upgrade notes

- Run `./dock update` (or reinstall), then `./dock start --build`. Images are retagged
  (`<name>:<env>`, `<name>:<env>-octane`), so the first start rebuilds.
- **Default PHP is 8.5.** Pin `PHP_VERSION=8.4` (or 8.3) in `.env` if the app isn't ready.
- Relative `STORAGE_MOUNT_PATH` / `DB_MOUNT_PATH` now resolve from the project root, as documented.
  Before, compose resolved them from `docker/compose/`: a production `./storage` actually mounted an empty
  `docker/compose/storage`. Data already in `docker/compose/db-data` keeps being used (dock prints a
  warning); move it to `./db-data` when convenient and add `/db-data` to `.dockerignore`/`.gitignore`.
- DB / Redis / Mailpit / Meilisearch / phpMyAdmin / Gotenberg / FastCGI ports bind to `127.0.0.1`
  (`SERVICES_BIND`). Host-side ports moved to `FORWARD_DB_PORT` / `FORWARD_REDIS_PORT`, so `DB_PORT` and
  `REDIS_PORT` are again only what the app connects to.
- `SERVER=artisan` runs under supervisor on container port 8000: `./dock start` returns, logs are in
  `./dock logs app`.
- Meilisearch default is v1.54 (was v1.5): an existing index needs a dump/import or `scout:import`, or pin
  `MEILISEARCH_VERSION=v1.5.0`.
- Production app memory limit default 1G (`APP_MEMORY_LIMIT`), was 512M.
- Restart policy outside local is `unless-stopped` (was `always`).

### Fixed

- Installer died at the first step on Linux (`((step++))` under `set -e`, bash ≥ 4).
- Production images shipped the host's `bootstrap/cache/packages.php`: dev-only providers (e.g. Pail)
  broke artisan with `--no-dev`. The manifest is rebuilt in the image.
- `dock artisan/composer/migrate/deploy` ran as root, leaving root-owned `storage/logs` and caches the app
  couldn't write. Everything runs as `laravel` now.
- Global flags were parsed anywhere: `./dock artisan test -v`, `./dock npm version`, `./dock composer -V`
  were swallowed by dock. Wrapped tools now get their arguments verbatim.
- `docker exec -it` failed without a TTY (CI, pipes): `-t` is only added for terminals.
- `./dock npm` failed: Node wasn't in the runtime image. Local image ships Node 24 (also enables
  `octane --watch`).
- `git fetch`/`git pull` failures in deploy were not detected (grep in the pipeline masked exit codes);
  pull is now `--ff-only` and stops on divergence. Deploy checks the checked-out branch matches `BRANCH`.
- Deploy continued and reported success after failed migrations; it now exits non-zero.
- Deploy as root made `.env` unreadable for the container user (600 root-owned); ownership is fixed.
- `start --no-cache` was parsed but ignored.
- `APP_ENV=development` mounted non-existent ini/supervisor files.
- phpMyAdmin with PostgreSQL broke compose (`depends_on: mariadb`); now a clear validation error.
- Typos in `SERVICES` were silently ignored; now an error.
- `dock shell` fell back to `sh` whenever the bash session exited non-zero.
- Ctrl+C during waits didn't stop dock (INT trap without exit).
- `APP_PORT=8080 ./dock start` was overridden by `.env`; shell variables now win.
- Port checks warned about ports held by the project's own running containers.
- Queue workers that crashed while `vendor/` was missing stayed FATAL after `composer install`.
- `E_STRICT` (deprecated in PHP 8.4) removed from ini files.

### Security

- Auxiliary service ports and php-fpm's FastCGI port no longer published on all interfaces (Docker
  bypasses `ufw`; exposed FastCGI allows code execution).
- nginx/Caddy only mount `public/` and `storage/` instead of the whole project (`.env` included).
- Random `DB_PASSWORD` generated at install; `doctor`/`deploy` warn about defaults, `APP_DEBUG=true`
  outside local and readable `.env`.
- DB CLI/dump pass passwords via environment, not argv.
- `nginx`: `server_tokens off`, `Referrer-Policy`; Caddy: `Referrer-Policy`.
- Container log rotation (json-file, 3 × 10 MB).
- FrankenPHP 1.13.0 (fixes 5 upstream CVEs) downloaded from its current `php/frankenphp` repo; the PHP
  extension installer comes from its versioned image instead of an unpinned `releases/latest` download.

### Changed

- Dockerfile rewritten: shared `base` stage (extensions compiled once instead of twice), `local` target
  without app code (builds in seconds, no build context), `node_modules` and Node no longer shipped in
  production images, FrankenPHP only in octane images, BuildKit caches for composer/npm.
- Versions: PHP 8.5 (`PHP_VERSION`), Debian trixie, Node 24 LTS, FrankenPHP 1.13.0, Redis 8, pgvector
  0.8.7, Mailpit v1.31, Meilisearch v1.54, phpMyAdmin 5.2 (official image), nginx stable, Caddy 2.
  All image tags overridable from `.env`.
- Scheduler uses `schedule:work` (no drift); local queue uses `queue:listen` (picks up code changes).
- App healthcheck checks supervisor programs instead of `php -v`.
- MariaDB uses `MARIADB_*` variables and `MARIADB_AUTO_UPGRADE`; root password `DB_ROOT_PASSWORD`.
- Installer keeps an existing `.env` and merges the dock settings; `.dockerignore`/`.gitignore` are merged
  instead of replaced; new projects use `composer create-project` in the image.
- Scripts slimmed down: dead code (spinner, legacy compose paths, unused helpers) removed.

### Terminal UI

- `start`, `restart`, `stop`, `build` and `deploy` run as numbered steps (`✓ [3/9] Building image 33s`)
  with a spinner that shows the live last log line. Full output only with `-v` or on failure, where the
  relevant tail is printed (BuildKit stack traces stripped) plus the path of the full log.
- Notes under steps: migrations that ran, backup file, warnings raised inside a step.
- `status` and the end of `start`/`deploy` show one table (service, state, health, published ports)
  and a summary box with total time and the app/service URLs.
- One-line environment summary under the header; deploy preview shows paths relative to the project.
- Plain output (no colors, no spinner) without a TTY or with `NO_COLOR`; `-q` prints only errors;
  Ctrl+C stops cleanly and restores the cursor.

### Added

- Commands: `build`, `config`, `php`, `npx`, `node`, `test`, `pint`/`format`, `db`, `db:dump`,
  `db:restore`, `doctor`, `update`, `help <command>`; `deploy --backup`; `shell --root`; `exec --root`;
  global `-y`.
- `PHP_EXTENSIONS` for extra extensions, `NO_COLOR` support.
- `docker/AGENTS.md` agent guide, linked from the project's `AGENTS.md`/`CLAUDE.md`.
- `make lint` (bash -n, shellcheck, compose matrix), GitHub Actions CI, `.editorconfig`, `.shellcheckrc`.

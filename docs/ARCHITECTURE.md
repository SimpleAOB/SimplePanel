# SimplePanel architecture (v0.3)

SimplePanel is a free, self-hosted server control panel: point it at a fresh VPS,
run one command, then deploy apps from a Git repository or a Docker image with
a domain and automatic HTTPS.

This document explains the moving parts and why each was picked. The guiding
rules are **secure by default**, **low overhead**, and **simple by default, with
an advanced view for everything else**.

## Big picture

```
                 Internet
                    │ 80 / 443
          ┌─────────▼──────────┐
          │  Traefik v3        │  routes by Host(), gets Let's Encrypt certs
          │  (file provider)   │  NO docker socket mounted
          └─────────┬──────────┘
                    │  one network per project (sp_<project>_web)
     ┌──────────────┼────────────────────────┐
     │              │                        │
┌────▼─────┐  ┌─────▼─────┐            ┌─────▼─────┐
│SimplePanel│  │ app: blog │   ...      │ app: api  │   Docker Swarm services
│ (Go + UI) │  └───────────┘            └───────────┘
└────┬──────┘
     │ docker.sock (manager node only)
┌────▼──────────────┐
│ Docker Engine     │  Swarm mode, single node in v0.1
└───────────────────┘
```

Everything, SimplePanel included, runs as a Docker Swarm service.

### Networks

Projects are isolated from each other: no network is shared by services of
two projects, so project A's API can't reach project B's database or apps.

- `simplepanel`: overlay network for Traefik and the panel only.
- `sp_<project>`: the project's private network. Every app and database in
  the project joins it, with its short name as an alias (`db`, `api`).
  **Databases join only this network**, so the proxy can't reach them
  either.
- `sp_<project>_web` (attachable): the project's regular apps and Traefik,
  so domains reach the apps. Created with the project's first app.

Traefik is attached to each `sp_<project>_web` network live
(`POST /networks/{id}/connect`) instead of through its Swarm spec, because a
spec change restarts Traefik and would drop every site on the server for a
moment whenever a project is created. The panel re-attaches a Traefik
container that Swarm restarted within a few seconds (`WatchProxyNetworks`).
Two Docker quirks shape this: a Swarm-managed container can only be
attached to a network that a task already uses on the server (so the
project's first app starts before the proxy joins), and Swarm doesn't know
the address such an attachment takes (so it could give it to a new task).
Each `sp_<project>_web` network therefore gets its own /24 from
`10.250.0.0/15` (`SP_EDGE_POOL`); Swarm hands out only `.128-.254` to tasks
and the proxy takes a fixed address from `.2` up.
On upgrade from a version with a shared app network, `MigrateNetworks` moves
each app onto its project's network with a start-first rolling update, one
app at a time (sites stay up; a small server runs at most one extra copy).
Apps can no longer reach the panel's port 3000 from inside; they use its
public address like any other client.

## Components

### 1. SimplePanel server: Go, single static binary

- **Why Go:** one small static binary with no runtime to patch, a strong
  standard library for HTTP and crypto, memory safety, and first-class
  Docker ecosystem. The web UI is embedded with `go:embed`, so the whole panel
  is one file in one container image.
- **Few dependencies on purpose.** We talk to the Docker Engine API directly
  over the unix socket with a small typed client (`internal/docker`) instead of
  pulling in the full Docker SDK and its transitive tree. Third-party Go
  modules are limited to:
  - `modernc.org/sqlite` (pure-Go SQLite, no cgo) for state
  - `golang.org/x/crypto` for bcrypt
  - `gopkg.in/yaml.v3` for writing Traefik config
- **State:** one SQLite file at `/data/simplepanel.db` (Docker volume
  `simplepanel-data`). It stores users, sessions, projects, apps, domains and
  deployment history. Docker is the source of truth for *what is running*;
  SQLite is the source of truth for *what should be running*.

### 2. Runtime: Docker Swarm

- Each app becomes one Swarm **service** named `<project>_<app>`.
- Updates use `update_config.order = start-first` with automatic rollback on
  failure. The new task starts before the old one stops, and Swarm's internal
  VIP load-balances between them, giving zero-downtime deploys.
- Swarm only waits for "ready" if the task has a health check; without one,
  the old task stops as soon as the new process starts, and visitors get 502s
  until the app listens. So apps with a domain get a readiness check
  (`internal/deploy/health.go`): the image's own `HEALTHCHECK` if it has one,
  otherwise `cmd/spprobe`, a small static binary that checks the domain
  ports (for apps without a domain, the image's EXPOSE port) accept connections (or, in advanced settings, that a health URL
  answers 2xx/3xx). The panel copies it into the `simplepanel-probe` volume
  with a helper container and mounts that read-only at `/.simplepanel` in
  app containers, so it works in images with no shell or curl. Traefik
  routers also get a `retry` middleware, so a request that hits the
  hand-over (connection refused or reset) is tried again.
- Databases use `stop-first` instead: two database processes must never
  share a data directory, so a database restarts briefly on redeploy.
- Swarm VIPs need the `ip_vs` kernel module. On VPS kernels without it (some
  LXC/OpenVZ hosts) the installer sets `SP_ENDPOINT_MODE=dnsrr`, and apps use
  DNS round-robin instead.
- v0.1 targets a single node. Images built from Git live in the local image
  store. Multi-node support (a built-in registry) is planned for later.

### 3. Reverse proxy: Traefik v3

- **Why Traefik:** native Let's Encrypt (HTTP-01), hot-reloading dynamic
  config, low memory use, and it is the most widely known proxy among
  self-hosters, so its YAML is familiar.
- **Security choice:** Traefik does *not* get the Docker socket. SimplePanel
  writes Traefik's dynamic configuration as YAML files to a shared volume
  (`/etc/traefik/dynamic`), and Traefik's file provider watches that folder.
  If Traefik (the internet-facing process) were ever compromised, it would
  not get root on the host via the socket.
- Traefik's ports are published in host mode so apps see real client IPs.
- Users who know Traefik can drop their own `*.yml` files into the dynamic
  folder; SimplePanel only manages files prefixed `sp-`.
- HTTP on port 80 redirects to HTTPS except for ACME challenges. Certificates
  are stored in the `simplepanel-traefik-certs` volume.

### 4. Web UI: Svelte 5 + Vite

- **Why Svelte:** a compiled framework with a very small runtime, so the
  embedded bundle stays small and fast on cheap VPSes.
- **Simple by default:** the app form shows only what you need (source,
  domain, port, env vars). An **Advanced view** toggle (remembered per browser)
  reveals replicas, CPU/memory limits, volumes, command override, Git branch,
  build path and Dockerfile path, and similar options.
- **Layered layout:** a narrow left rail of projects, then a sidebar listing
  the selected project's apps, then the main content area, with an optional
  right panel for details and logs.
- **Theming:** every colour, radius, font and spacing value is a CSS variable
  in `web/src/theme.css`. Components never hard-code visual values, so the
  project's visual style can be applied by editing that one file.

## Deploy flows

### Docker image
1. User enters an image (`nginx:1.27`, `ghcr.io/org/app:tag`).
2. SimplePanel pulls the image, then creates or updates the Swarm service.
3. Traefik config is rewritten for the app's domains.

### Git repository
1. User enters a repo URL (and optionally branch, build context and
   Dockerfile path in the advanced view). Private repos use an access token,
   stored server-side and never sent back to the browser.
2. SimplePanel runs `git clone --depth 1` into a temp dir, tars the build
   context, and calls Docker's `/build` API. The build log streams into the
   deployment record and is visible in the UI.
3. The image is tagged `simplepanel/<project>_<app>:<deployment-id>` and the
   service is updated as above, **by image ID** (`sha256:…`), not by tag:
   Swarm tries to pull a tag every time a task starts, and `simplepanel/` is
   a Docker Hub namespace, so a tag would let whoever owns that namespace
   swap in their own image. Apps can't use `simplepanel/…` images or bare
   image IDs as their image, and a build only falls back to cached base
   images when the registry is rate limited or unreachable, not when an
   image doesn't exist there (so a Dockerfile can't `FROM` another
   project's build).
4. Each app gets a secret **deploy webhook URL** so a push to GitHub/GitLab can
   trigger a redeploy.

Build type is **Automatic** (default), **Dockerfile** or **Static site**.
Automatic uses the Dockerfile when the repo has one and a static site build
otherwise.

**Static sites**: SimplePanel generates a two-stage Dockerfile
(`internal/deploy/static.go`). The first stage copies the repo into a
builder image (`node:22-alpine` by default, configurable, e.g. a Hugo
image), installs Node dependencies when there is a `package.json`
(npm/pnpm/yarn by lockfile) and runs the optional build command. The second
stage is `nginx:stable-alpine` serving the output directory on port 80 with
no directory listings, dotfiles blocked (except `.well-known`), asset cache
headers, gzip and an optional single-page-app fallback to `index.html`.

Base images are refreshed on every build for security updates. If the
registry refuses (for example a Docker Hub rate limit), the build is retried
with the images already on the server.

**Build isolation** (`internal/deploy/buildnet.go`, `dockerfile.go`). Every
build step runs in a temporary container that is removed afterwards. Builds
run code from the repository and its packages, so they get the internet but
never the private network:

- Each build slot has its own bridge network (`sp-build0`, `sp-build1`, ...),
  so builds running at the same time can't reach each other.
- Before every build, a helper container (the panel's own image, on the host
  network with only `NET_ADMIN` added) loads iptables rules that drop
  anything a build sends to a private, link-local or shared address or to
  the server itself: other containers, databases with public access, the
  panel's port, the server's private network, a cloud metadata service. If
  the rules can't be loaded, the build doesn't start. They sit in the
  `mangle` table so Docker, ufw and similar tools don't remove them.
- Ports 80 and 443 on a public address of the server stay reachable, as from
  anywhere on the internet: a site build may call an API hosted on the same
  server by its domain.
- `ADD <url>` in a Dockerfile is downloaded by the Docker daemon, outside any
  container. SimplePanel downloads the file from inside the build network
  instead and turns the line into a `COPY`. A base image with an `ONBUILD
  ADD` that may download something, or an `ADD` whose source can't be worked
  out, stops the build.
- Not covered: base images are pulled by Docker itself, so a `FROM` that
  names a registry on the private network still works. Builds also share the
  server's kernel, like any container.

There is no switch to turn this off. Limits are settings (Settings >
Monitoring > Builds, stored under `build_limits`): CPU (automatic: every
core, at a quarter of a service's weight when the processor is busy), memory
(automatic: what services may use, at least 512 MB), time (automatic: 30
minutes) and how many builds run at once (automatic: 2).

### Private registries
Owners and admins save registry logins (username + access token) under
Settings > Registries; Docker's `/auth` endpoint checks each one before it is
saved. An image app uses the login for its image's registry: the deploy pulls
with `X-Registry-Auth`, and the same header on service create/update makes
Swarm hand the login to every node that runs a task, so other nodes and
rescheduled tasks can pull too. Restarts and scaling send no header, which
keeps the service's login; a deploy without a login sends `{}`, which clears
it. A login is only ever sent to its own registry: the API refuses a login
whose registry differs from the image's, and the deployer checks again. Git
builds pass all saved logins (one per registry) as `X-Registry-Config` for
private base images. Tokens are write-only: never in API responses, exports
(which only name the registry host) or deployment logs (masked). GHCR needs
a classic personal access token with `read:packages`; GitHub App tokens
can't pull from GHCR and expire after an hour, so the Git integration is not
reused for it.

Automatic builds for server apps without a Dockerfile (Nixpacks or
buildpacks) are planned.

### Log shipping

Destinations (Grafana Loki push API, RFC 5424 syslog over UDP/TCP/TLS,
OTLP/HTTP JSON, or a plain JSON array over HTTP) live in the
`log_destinations` table (`internal/logship`). The panel forwards logs itself
instead of switching Docker's log driver: changing the driver would restart
every service, needs a plugin for Loki, can stop containers from starting
when a syslog server is down, and would break the panel's own log views.

Every 5 seconds the shipper lists the containers labelled `simplepanel.app`
and follows the log stream (`/containers/{id}/logs?follow=1`) of each one a
destination wants; containers that start and exit between two polls are read
once from their first line. Lines go into a bounded queue per destination
(5,000 lines / 4 MB, oldest dropped) and out in batches of up to 1,000 lines
every second, with retries and backoff. Nothing runs without an enabled
destination. A checkpoint saved every 30 seconds lets a restarted panel catch
up (at most one hour back). Build logs (already masked) and cron output are
sent when they finish. Secrets are write-only, redirects are never followed,
and credentials are refused over plain HTTP unless the host is internal.

### Databases (PostgreSQL, MySQL, MariaDB, MongoDB, Redis)
1. User picks an engine and a name. SimplePanel generates a user, a random
   password (and a root password for MySQL/MariaDB) as environment variables
   and adds a named volume for the data directory.
   - MongoDB's user is the administrator the official image creates
     (`MONGO_INITDB_ROOT_*`, authenticated against `admin`), so the URL ends
     in `?authSource=admin`.
   - Redis has no user and its image reads no password variable, so the
     database gets a default command that starts
     `redis-server --appendonly yes --requirepass "$REDIS_PASSWORD"`. The
     command is visible (and editable) in Advanced view; the password
     itself only lives in the environment.
   - AI read-only access is only offered for the SQL engines.
2. The database is deployed like an image app (official images pinned to a
   major version, e.g. `postgres:17-alpine`), attached only to the project
   network.
3. The UI shows host, port, user, password and a connection URL to copy into
   an app's environment, e.g. `postgres://shop:…@shop_db:5432/shop`.

#### Public access
Owners and admins can let database tools connect from the internet (off by
default). SimplePanel never publishes the database's own port. Instead it
starts a small proxy service, `<project>_<db>_public`, from the panel's own
image (`simplepanel public-proxy`, see `internal/publicproxy`):

- It joins the project network and forwards to the database, so turning
  access on, off or changing it never restarts the database or its apps.
- Its port is published in **host mode** (not the routing mesh) so it sees
  each client's real address, which the IP allowlist needs. Updates are
  stop-first, and a proxy that can't start rolls back.
- TLS: the proxy terminates TLS for PostgreSQL (answers `SSLRequest`, and
  direct TLS for PostgreSQL 17 clients), MongoDB and Redis with a self-signed
  certificate made per database (fingerprint and download in Advanced view).
  MySQL and MariaDB encrypt end to end with the server's own certificate; the
  proxy only checks that the client asked for TLS. TLS is required by
  default.
- Limits: 60 new connections a minute (burst 30) and 32 open connections per
  address, 256 in total. Connections and refusals are logged (refusals at
  most once per address every 10 minutes, so scanners can't flood the log).
- Turning it on needs a password of at least 16 characters; `POST
  /api/apps/{id}/password` sets a new one inside the database and updates
  apps in the project that used the old one.
- Ports must be 1024-65535 and free: not used by SimplePanel, Swarm, another
  app, another Swarm service or a program on the host (read from the host's
  `/proc/1/net/tcp`).
- At startup the panel recreates missing proxies and moves them to its own
  current image (after an update), and removes proxies of databases that are
  no longer public. Deleting a database removes its proxy.

### Deploy webhooks
Each app has a secret webhook URL (`/api/hooks/deploy/<192-bit token>`),
which can be regenerated from the UI.
- A plain `POST` redeploys, which suits any CI/CD system.
- `?tag=1.4.2` on an image app switches the image tag, saves it and deploys.
- GitHub (`X-GitHub-Event`) and GitLab (`X-Gitlab-Event`) deliveries are
  recognised: only pushes to the app's branch (or the repository's default
  branch) deploy; other events are acknowledged and ignored.
- Webhook calls are rate-limited per IP.

### Export and import
`GET /api/projects/{id}/export` and `GET /api/apps/{id}/export` return a
versioned JSON document (`"simplepanel": 1`). `POST /api/import` recreates
a project, or a service inside an existing project.
- **No secrets out:** Git tokens, webhook tokens and database credentials
  are never exported. App env vars are included only with `?env=1`.
- **No secrets in:** imported database credential variables are dropped and
  regenerated; services from private repos must get a token again.
- **Strict validation:** unknown fields, trailing data and unsupported
  versions are rejected, every service goes through the same validation as
  the UI, and the whole document is validated before anything is created,
  so a bad import changes nothing. Domains already in use are skipped with a
  warning.

### MCP server (AI assistants)
`/mcp` speaks the MCP Streamable HTTP transport: one JSON-RPC message per
POST, answered with plain JSON (no SSE stream, no session state).
- **Auth:** `Authorization: Bearer sp_<64 hex>` API tokens, stored as
  SHA-256 hashes and shown once. Scopes are `read`, `manage` and `full`;
  `tools/list` only returns the tools the token's scope allows. Failed
  token attempts are rate-limited per IP, and requests with a foreign
  `Origin` are refused (DNS rebinding).
- **Same rules as the UI:** tools call the API handlers in-process, so
  validation and side effects are identical. Arguments are strictly
  decoded (unknown fields are errors) and services can be named
  `project/name`.
- **No secrets, at any scope:** env values, DB passwords, Git tokens and
  webhook URLs are never returned. Tool descriptions tell the AI to ask the
  user instead.
- **Audit log:** every changing call and every DB query is stored in
  `audit_log` with the token name and redacted arguments (env values and
  tokens replaced), and shown in Settings.
- **Read-only database access (opt-in per database):** SimplePanel creates
  `sp_ai_readonly` inside the database. PostgreSQL (15+) gets `CONNECT`,
  `USAGE` and `SELECT` on non-system schemas plus default privileges for
  tables the app user creates later; MySQL/MariaDB get `SELECT, SHOW VIEW`
  on the app's database. Queries run through the database's own client via
  `docker exec` in its container (no drivers in the panel, and the panel
  doesn't need to join the project network), in a read-only session with a
  10 s statement timeout. Plain queries are wrapped as
  `SELECT * FROM (…) LIMIT 501` and output is capped at 500 rows and 2 MB.
  The read-only user's password stays in SQLite and is never shown.

## v0.2 additions

### Users, roles and access

Users have a role: `owner` (the first account), `admin`, `developer` or
`viewer`. Admins see every project. Developers and viewers have
`all_projects` and/or per-project overrides in `project_access`. Each
request works out an access level for a project: View (1), Deploy (2:
create, configure, deploy, back up, restore into a new database) or Manage
(3: delete, restore over current data). The level is the lowest of the
user's role and, for API tokens, the token's scope (read = View,
manage = Deploy, full = Manage). Projects a user can't see answer 404.
Server settings, users, backup destinations and notification channels are
admin-only. Invite and password-reset links are one-time tokens valid for
seven days (`/#/invite/<token>`); only a SHA-256 of the token is stored.
Every change from the UI and from MCP tokens goes to `audit_log` with the
user.

### Backups

`internal/s3` is a small S3 client (SigV4, path-style or virtual-host
addressing, multipart uploads above 64 MB) with no SDK dependency.
`internal/backup` runs jobs:

- **Databases** are dumped with the engine's own tool inside the database
  container (`docker exec`): `pg_dump --clean --if-exists --no-owner`, or
  `mysqldump`/`mariadb-dump --single-transaction`. Restores pipe the dump
  back in the same way.
- **MongoDB** is dumped with `mongodump --archive` (all databases).
  `mongorestore --archive --drop` replaces the collections in the backup and
  skips `admin`, `config` and `local`, so a restore never changes users.
- **Redis** is saved with `redis-cli --rdb` (a point-in-time snapshot).
  Restoring stops the database, replaces its data volume with the snapshot
  (as `dump.rdb` and as the base of a fresh append-only file, since Redis
  ignores `dump.rdb` when AOF is on) and starts it again.
- **App volumes** are archived by a short-lived helper container
  (`alpine`, no network) that mounts the volumes read-only. Restoring
  scales the app to 0, replaces the volume contents and scales it back.
- **SimplePanel's config** is a `VACUUM INTO` snapshot of its SQLite file.

The stream is gzipped, optionally encrypted with age (scrypt passphrase per
destination) and uploaded as
`<folder>/<project>/<service>/YYYYMMDD-HHMMSS-<kind>.<ext>.gz[.age]`, where
`<ext>` is `sql`, `archive` (MongoDB), `rdb` (Redis), `tar` or `db`.
Schedules are five-field cron expressions checked every 30 seconds;
scheduled backups beyond the job's “keep” count are deleted. At most two
backups run at once, one per service.

### Monitoring

`internal/monitor` samples every 30 seconds: server CPU, memory and network
from `/proc` (the host's, mounted at `/host/proc`), disk from `statfs` on
the data folder, and per-service figures from Docker's one-shot container
stats, summed over a service's replicas. Samples go to the `metrics` table:
raw for 24 hours, then 5-minute averages for the retention period (14 days
by default). Alerts fire when a level stays above its threshold for N
minutes, and once more when it recovers. A service whose tasks keep failing
sends a “keeps crashing” event.

### Notifications

`internal/notify` sends events to Discord, Slack, Telegram, email (SMTP
with STARTTLS or TLS) and generic webhooks (JSON, signed with
`X-SimplePanel-Signature: sha256=<HMAC>` when a secret is set). Channels
pick their events and, optionally, projects. Secret settings are never sent
back to the browser. Each delivery is logged.

### Automatic subdomains

With a wildcard domain set, the Traefik file config gets one extra HTTPS
router per app for `<app>-<project>.<wildcard>`, pointing at the app's HTTP
port (its own setting, else its first domain's port, else 80). Apps can
turn it off.

## v0.3 additions

### Git providers (GitHub and GitLab)

Connections live in the `git_providers` table. An app links to one with
`git_provider_id` and `git_repo` (`owner/name`); its clone URL is still
stored, so unlinking keeps it deployable.

- **GitHub** uses the [app manifest flow](https://docs.github.com/apps/sharing-github-apps/registering-a-github-app-from-a-manifest):
  the browser form-POSTs a manifest to github.com, the owner approves it, and
  GitHub redirects back to `/api/git/github/callback` with a one-time code
  that SimplePanel converts into the app's ID, private key, webhook secret and
  client secret. Each install therefore owns its own GitHub App; there is no
  central app or relay. The callback is authenticated by a one-time `state`
  (1 hour), because the `SameSite=Strict` session cookie isn't sent on a
  cross-site redirect. API calls use an RS256 app JWT exchanged for
  installation tokens, cached until shortly before they expire. Clones use
  an installation token scoped to the repository.
- **GitLab** (gitlab.com or self-hosted) uses an access token with `api`
  scope. Linking an app adds a project webhook pointing at
  `/api/hooks/gitlab/{id}` with a random `X-Gitlab-Token`.
- **Webhooks.** `/api/hooks/github` finds the connection by checking the
  `X-Hub-Signature-256` HMAC against each GitHub connection's secret.
  Events are parsed into one shape (push, pull request opened, updated,
  closed) and matched against linked apps by repository and branch.
- **Commit status and comments.** Deploys report pending, success or
  failure on the commit (context `SimplePanel: project/app`). Previews also
  upsert one comment on the pull request with the preview URL.
- **Deploy keys.** Unlinked apps can get an Ed25519 SSH key pair; the public
  half goes into the repository as a read-only deploy key and the app uses a
  `git@` URL. Clones run `ssh` with `StrictHostKeyChecking=accept-new` and a
  per-app known_hosts file, seeded with the published host keys of
  github.com, gitlab.com and bitbucket.org; other hosts are pinned on first
  use.

### Pull request previews

A preview is an ordinary app row with `parent_app_id` and `pr_number`, named
`<app>-pr-<n>`. On each pull request event the parent's settings are copied,
`preview_env` is applied on top of its variables, and the PR's head branch is
deployed with 1 replica, no published ports and its own volumes, reached on
its automatic subdomain (so previews need a wildcard domain). Closing the
pull request removes the service and its volumes. Limits and safety: at most
10 previews per app, pull requests from forks are skipped (their code is
never cloned), and previews never get backups, cron jobs or a deploy webhook
of their own.

### Cron jobs

`internal/cron` checks every few seconds for due jobs (standard 5-field
cron, times in the server's time zone) and runs each one with `docker exec`
in a running task container of the service, wrapped in `timeout` when the
image has it. Output keeps the last 64 KB, at most 4 jobs run at once, a job
still running when it comes due again is recorded as skipped, and the last
50 runs per job are kept. A failed run sends the `cron.failed`
notification.

### Public API and CLI

The REST API that the UI uses also accepts `Authorization: Bearer` tokens.
Tokens carry an `api_access` flag: only tokens created under API & CLI have
it, so tokens made for AI assistants stay MCP-only. **No token reads
secrets, at any scope** (the owner's rule, as for the MCP): environment
variable values come back as names only (`KEY=`), and database passwords,
connection URLs with passwords and deploy webhook URLs are left out. Tokens
can still *write* variables (`PATCH /api/apps/{id}/env`, `sp env set`), and
sending the names-only list back unchanged in an app update keeps the
values. A token's level is the lower of its scope and its user's role.
Requests that could grant more access or reveal secrets (users, tokens, Git
connections, backup keys and destinations, panel backups, exports with
variable values, webhook rotation) are session-only. Token requests are logged in the
activity log with source `api`. Bearer requests skip the CSRF header check,
since browsers never attach them automatically.

`cmd/sp` is a small stdlib-only CLI built for Linux, macOS and Windows on
every release. It stores the URL and token in the user's config directory
(mode 0600); `SP_URL` and `SP_TOKEN` override it for CI. See
[API.md](API.md).

## Database Query tab

A built-in, read-only query tool on every database (no phpMyAdmin or
similar to deploy). Code: `internal/deploy/dbquery.go`, `mongoparse.go`,
`internal/api/query.go`, `web/src/components/QueryView.svelte`.

- **The database enforces read-only.** The first time someone uses the tab,
  SimplePanel creates a dedicated user `sp_query_ro` inside that database
  (password kept on the server, never shown): SELECT/SHOW VIEW only on
  PostgreSQL, MySQL and MariaDB (plus read-only sessions and a statement
  timeout per query), the `readAnyDatabase` role on MongoDB (no access to
  users or password hashes), and an ACL user with `+@read -@dangerous` on
  Redis. If the user goes missing (Redis restarts, a restore) the panel
  recreates it and retries once.
- **No exposed ports, no drivers.** Queries run through the database's own
  client inside its container (`psql`, `mysql`/`mariadb`, `mongosh`,
  `redis-cli`), like AI read-only access. The clients must never interpret
  the user's text as their own commands (psql's `\!` and mysql's `system`
  run a shell in the container): psql refuses a query that starts with a
  backslash, MySQL/MariaDB queries reach the server hex-encoded through
  `PREPARE` (one statement at a time), and Redis commands can't start with
  a `-` option. Queries that outlive the time limit (a user can lift its own
  `statement_timeout`; MySQL's `max_execution_time` only covers SELECT) are
  ended with `pg_terminate_backend` or `KILL` when the panel stops waiting.
- **MongoDB queries are parsed, not evaluated.** `db.orders.find({...}).sort(...)`
  is parsed by the panel into collection, method and Extended JSON
  arguments and handed to a fixed mongosh script as data, so no JavaScript
  the user types ever runs (mongosh could otherwise read files in the
  container); `$where`, `$function` and `$accumulator`, which run
  JavaScript on the server, are refused at any depth. Only find, findOne,
  aggregate (without `$out`/`$merge`),
  countDocuments, estimatedDocumentCount and distinct are accepted.
- **Who:** owners and admins always; developers and viewers need the
  "Query databases" permission (`users.db_query`, off by default) and
  access to the project.
- **Limits:** 30 s and 1,000 rows by default, up to 120 s and 10,000 rows
  (Advanced view). Every query and table browse is in the activity log with
  its text. History is per user (last 100); saved queries are shared per
  database.

## Web terminal

A shell in a running container, on every service's **Terminal** tab. Code:
`internal/docker/terminal.go`, `internal/deploy/terminal.go`,
`internal/api/terminal.go`, `web/src/components/TerminalView.svelte`
(xterm.js, loaded only when the tab is opened).

- **How:** the browser opens a WebSocket; the panel starts a Docker exec
  with a terminal and copies bytes both ways. bash is used if the image has
  it, else sh. The shell runs as the image's user (root is an Advanced
  option), inside the container's own memory and CPU limits.
- **Who:** browser sessions only, never API tokens (a shell can read every
  secret of its service) and so never the MCP server or the CLI. Owners and
  admins always; developers need the "Open terminals" permission
  (`users.terminal`, off by default) and Deploy access to the project.
  Viewers never. The session, role and permission are checked again every 5
  seconds, and an open terminal ends as soon as any of them is gone.
- **Origin check:** the WebSocket is refused unless its `Origin` is the
  panel's own address. Session cookies are also sent for requests from apps
  on sibling subdomains, and WebSockets skip CORS.
- **Only app containers:** the container is looked up from the service, never
  taken from the browser, and must carry that service's Swarm label.
  Containers that are privileged, share the server's processes or have a
  server folder (such as the Docker socket) mounted are refused, so a
  terminal can't reach SimplePanel's own container or commands meant for
  the server's own shell.
- **Clean-up:** Docker leaves an exec running when its connection closes, so
  the start script reports the shell's process ID first and the panel ends
  that shell on disconnect (hang-up, then kill). SimplePanel shutting down
  ends all terminals too.
- **Limits:** 5 terminals per user and 20 in total; closed after 30 minutes
  without input or output, or after 12 hours.
- **Activity log:** opening and closing, with who, where and how long. What
  is typed is not recorded, because it can contain passwords.

## Security model

- **First-run setup:** the first visitor creates the admin account. Until that
  happens, the install script prints the panel URL so the owner can claim it
  immediately. Setup is locked once an admin exists.
- **Passwords:** bcrypt (cost 12), minimum length 10.
- **Two-factor sign-in:** optional per user (Settings → Account): TOTP codes
  (RFC 6238, one step of clock drift) or ten one-time backup codes, stored as
  hashes. No session exists until the code is right, a code works once, and
  five wrong codes lock the account's second step for 15 minutes. Password
  reset links don't skip it. Turning it on takes the password; turning it off
  or making new backup codes takes the password and a code. Admins can turn it
  off for other users, never for the owner. API tokens are separate
  credentials and don't ask for a code.
- **Owner recovery:** see [below](#owner-recovery).
- **Sessions:** 256-bit random tokens, stored server-side as SHA-256 hashes;
  cookie is `HttpOnly`, `SameSite=Strict`, and `Secure` when served over HTTPS.
- **CSRF:** `SameSite=Strict` cookie plus a required `X-SimplePanel` header on
  every state-changing API request (browsers cannot add custom headers
  cross-site without a CORS preflight, which we never allow).
- **Login throttling:** per-IP rate limit on login attempts.
- **Secrets:** Git tokens are never returned by the API and are masked in
  build logs. They reach `git` through `GIT_CONFIG_*` environment variables
  scoped to the repository host, never the command line or the cloned
  repo's config. Clones only allow the `https` and `ssh` protocols; SSH
  deploy keys are never returned by the API. Secrets are stored
  unencrypted in SQLite on a root-only volume; anyone with root on the host
  already controls Docker, so encryption at rest is deferred.
- **Input validation:** project/app names are restricted to
  `[a-z0-9-]`, domains are validated, image references are validated, and
  nothing user-supplied is passed through a shell (`git` is executed with an
  argument list, never `sh -c`).
- **Security headers:** strict CSP, `X-Frame-Options: DENY`,
  `Referrer-Policy: same-origin`, `X-Content-Type-Options: nosniff`.
- The panel listens on port 3000 for first setup. Once the owner sets a panel
  domain, it is reachable over HTTPS through Traefik and port 3000 can be
  closed with the firewall.

### Owner recovery

`sudo simplepanel-recover` sets a new owner password, turns off the owner's
two-factor sign-in, or both. The installer writes it to
`/usr/local/sbin` on the server; the image has no such command. It talks to
the panel over a Unix socket in the panel's data volume (mode 0600), so it is
not part of the HTTP API and no port, session, token or AI can reach it.

The panel then checks where the caller runs (`internal/hostproof`). It hands
out a random name, the script gives its own process that name (the kernel
lets only a process rename itself), and the panel looks that process up in
the server's `/proc`, which the installer mounts read-only. The process must
be root, have a terminal, be in the server's own PID namespace, and neither
it nor any parent may be in a container's cgroup or below a container
runtime. That is checked again on every step.

| From | Result |
| --- | --- |
| A root terminal on the server (SSH or console) | works |
| `docker exec`, `docker run`, also with the socket or data volume mounted | refused |
| `docker run --pid=host --privileged`, also through `nsenter` | refused |
| Panel cron jobs, the API, MCP, app containers | refused |
| Host cron, scripts and `ssh server command` without a terminal | refused |

**What this can't stop:** someone who already has root on the server, or
unrestricted access to Docker's socket, which amounts to the same. They can
replace SimplePanel, edit its database, or use Docker to change the server
until a process of theirs passes as a login. The checks keep the command from
being a shortcut; they don't take root away from root.

Every use signs the owner out everywhere, is in the activity log and sends
the "Owner sign-in recovered on the server" notification to channels that
have it selected. A new password also revokes the owner's API tokens, as
password reset links do.

## Install

```
curl -fsSL https://raw.githubusercontent.com/SimpleAOB/SimplePanel/main/install.sh | sudo sh
```

The script:
1. Checks it is running as root on a supported Linux (Ubuntu/Debian first).
2. Installs Docker from Docker's official script if missing.
3. Initialises Swarm (`docker swarm init`) if needed.
4. Creates the `simplepanel` overlay network and volumes.
5. Starts the `simplepanel` and `simplepanel-traefik` services.
6. Adds the `simplepanel-recover` command.
7. Prints the panel URL.

Re-running the script upgrades SimplePanel in place.

## Updating from inside the panel

`internal/update` follows the **stable channel**: the newest GitHub release
of `SimpleAOB/SimplePanel` that isn't a draft or pre-release. The server
checks every 6 hours (and when an admin presses Check now) and stores the
result; browsers only read it. A new release shows an admin-only banner and
sends one "SimplePanel update available" notification.

An update, started by an owner or admin (or automatically, if turned on):

1. pulls `ghcr.io/simpleaob/simplepanel:<version>`;
2. refuses the image unless its OCI labels name that version, this
   repository and the commit the release tag points at, then pins it by
   digest (`:0.4.0@sha256:...`);
3. saves a copy of the database to `/data/updates` (the newest 3 are kept);
4. updates the panel's own Swarm service with the pinned image, a health
   check that runs every 2 seconds while starting, and
   `UpdateConfig {Order: stop-first, FailureAction: rollback, Monitor: 30s}`.

The spec is edited as raw JSON so fields SimplePanel doesn't model survive.
Swarm, not the panel, carries the update out, so it completes although the
old panel is stopped part way. The panel is replaced **stop-first**: it
publishes port 3000 in host mode and SQLite has one writer, so two copies
can't run at once. It is away for a few seconds; apps, databases and Traefik
are separate services and keep running. If the new version fails its health
check or crashes within 30 seconds, Swarm rolls back to the previous spec.

The job is saved in the `settings` table before the hand-over. Whichever
version boots next compares its own version with the job and records
"updated" or "rolled back" in the activity log and as a notification.

Only the latest offered release can be installed, so the API can't be used
to downgrade. Builds of `main` (`:edge`) have no version number: they are
offered a release only when GitHub's compare API says the release contains
the running image's commit. Custom images (`SP_IMAGE` pointing elsewhere)
aren't updated in-panel.

## Repository layout

```
cmd/simplepanel/      main entrypoint
cmd/sp/               the sp command-line client
internal/update/      in-panel updates: release check, verify, Swarm hand-over
internal/api/         HTTP handlers, auth, middleware
internal/cron/        cron job scheduler
internal/gitprovider/ GitHub App and GitLab API clients, webhook parsing
internal/twofactor/   authenticator codes, backup codes, QR code
internal/hostproof/   checks that recovery runs in a terminal on the server
internal/docker/      minimal Docker Engine API client
internal/deploy/      git clone + build + service create/update
internal/proxy/       Traefik dynamic config writer
internal/store/       SQLite persistence and migrations
internal/web/         embedded UI assets
web/                  Svelte UI source (theme in web/src/theme.css)
install.sh            one-line installer
Dockerfile            builds the SimplePanel image
```

## Out of scope for now (planned)

- Webhook signature verification (HMAC) in addition to the secret URL
- OAuth for the MCP endpoint (tokens are pasted into the AI app for now)
- App templates
- Bitbucket and Gitea connections (they work today through webhook URLs and
  deploy keys)
- Builds without a Dockerfile (Nixpacks)
- Multi-node clusters with a built-in registry

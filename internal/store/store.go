// Package store persists SimplePanel's desired state in SQLite.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// ErrConflict is returned on unique constraint violations.
var ErrConflict = errors.New("already exists")

type Store struct{ db *sql.DB }

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite: serialise writers, avoids SQLITE_BUSY
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

var migrations = []string{
	`CREATE TABLE users (
		id INTEGER PRIMARY KEY,
		username TEXT NOT NULL UNIQUE,
		password_hash TEXT NOT NULL,
		created_at INTEGER NOT NULL
	);
	CREATE TABLE sessions (
		token_hash TEXT PRIMARY KEY,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		expires_at INTEGER NOT NULL
	);
	CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
	CREATE TABLE projects (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL UNIQUE,
		created_at INTEGER NOT NULL
	);
	CREATE TABLE apps (
		id INTEGER PRIMARY KEY,
		project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		source TEXT NOT NULL,
		image TEXT NOT NULL DEFAULT '',
		git_url TEXT NOT NULL DEFAULT '',
		git_branch TEXT NOT NULL DEFAULT '',
		git_token TEXT NOT NULL DEFAULT '',
		build_path TEXT NOT NULL DEFAULT '',
		dockerfile TEXT NOT NULL DEFAULT '',
		env TEXT NOT NULL DEFAULT '',
		replicas INTEGER NOT NULL DEFAULT 1,
		cpu_limit REAL NOT NULL DEFAULT 0,
		memory_mb INTEGER NOT NULL DEFAULT 0,
		command TEXT NOT NULL DEFAULT '',
		volumes TEXT NOT NULL DEFAULT '[]',
		ports TEXT NOT NULL DEFAULT '[]',
		webhook_token TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		UNIQUE(project_id, name)
	);
	CREATE TABLE domains (
		id INTEGER PRIMARY KEY,
		app_id INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
		host TEXT NOT NULL UNIQUE,
		port INTEGER NOT NULL,
		https INTEGER NOT NULL DEFAULT 1
	);
	CREATE TABLE deployments (
		id INTEGER PRIMARY KEY,
		app_id INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
		status TEXT NOT NULL,
		trigger TEXT NOT NULL,
		image TEXT NOT NULL DEFAULT '',
		log TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		finished_at INTEGER
	);
	CREATE INDEX deployments_app ON deployments(app_id, id DESC);`,
	// v2: databases are apps with a non-"app" kind (postgres, mysql, mariadb, mongo, redis).
	`ALTER TABLE apps ADD COLUMN kind TEXT NOT NULL DEFAULT 'app';`,
	// v3: static site builds for Git apps.
	`ALTER TABLE apps ADD COLUMN build_type TEXT NOT NULL DEFAULT 'auto';
	ALTER TABLE apps ADD COLUMN build_image TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN build_command TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN output_dir TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN spa INTEGER NOT NULL DEFAULT 0;`,
	// v4: API tokens for the MCP endpoint, and an audit log of what they did.
	`CREATE TABLE api_tokens (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		token_hash TEXT NOT NULL UNIQUE,
		scope TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		last_used_at INTEGER
	);
	CREATE TABLE audit_log (
		id INTEGER PRIMARY KEY,
		token_id INTEGER,
		token_name TEXT NOT NULL,
		action TEXT NOT NULL,
		target TEXT NOT NULL DEFAULT '',
		args TEXT NOT NULL DEFAULT '',
		ok INTEGER NOT NULL,
		error TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	);
	CREATE INDEX audit_log_created ON audit_log(id DESC);
	ALTER TABLE apps ADD COLUMN ai_access INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE apps ADD COLUMN ai_password TEXT NOT NULL DEFAULT '';`,
	// v5 (SimplePanel 0.2): users and roles, auto subdomains, monitoring,
	// notifications and backups.
	`ALTER TABLE users ADD COLUMN role TEXT NOT NULL DEFAULT 'owner';
	ALTER TABLE users ADD COLUMN all_projects INTEGER NOT NULL DEFAULT 1;
	CREATE TABLE project_access (
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
		role TEXT NOT NULL,
		PRIMARY KEY (user_id, project_id)
	);
	CREATE TABLE invites (
		token_hash TEXT PRIMARY KEY,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		kind TEXT NOT NULL,
		expires_at INTEGER NOT NULL
	);
	ALTER TABLE api_tokens ADD COLUMN user_id INTEGER REFERENCES users(id) ON DELETE CASCADE;
	UPDATE api_tokens SET user_id = (SELECT MIN(id) FROM users);
	ALTER TABLE audit_log ADD COLUMN user_id INTEGER;
	ALTER TABLE audit_log ADD COLUMN username TEXT NOT NULL DEFAULT '';
	ALTER TABLE audit_log ADD COLUMN source TEXT NOT NULL DEFAULT 'mcp';

	ALTER TABLE apps ADD COLUMN auto_domain INTEGER NOT NULL DEFAULT 1;
	ALTER TABLE apps ADD COLUMN http_port INTEGER NOT NULL DEFAULT 0;

	CREATE TABLE metrics (
		target INTEGER NOT NULL,
		res INTEGER NOT NULL,
		ts INTEGER NOT NULL,
		cpu REAL NOT NULL,
		mem INTEGER NOT NULL,
		mem_limit INTEGER NOT NULL,
		net_rx REAL NOT NULL,
		net_tx REAL NOT NULL,
		disk_used INTEGER NOT NULL DEFAULT 0,
		disk_total INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (target, res, ts)
	) WITHOUT ROWID;
	CREATE INDEX metrics_ts ON metrics(res, ts);

	CREATE TABLE notify_channels (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		type TEXT NOT NULL,
		config TEXT NOT NULL,
		events TEXT NOT NULL,
		projects TEXT NOT NULL DEFAULT '[]',
		enabled INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL
	);
	CREATE TABLE notify_log (
		id INTEGER PRIMARY KEY,
		channel_id INTEGER NOT NULL REFERENCES notify_channels(id) ON DELETE CASCADE,
		event TEXT NOT NULL,
		title TEXT NOT NULL,
		ok INTEGER NOT NULL,
		error TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	);
	CREATE INDEX notify_log_channel ON notify_log(channel_id, id DESC);

	CREATE TABLE backup_destinations (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL UNIQUE,
		endpoint TEXT NOT NULL DEFAULT '',
		region TEXT NOT NULL DEFAULT '',
		bucket TEXT NOT NULL,
		prefix TEXT NOT NULL DEFAULT '',
		access_key TEXT NOT NULL,
		secret_key TEXT NOT NULL,
		path_style INTEGER NOT NULL DEFAULT 0,
		passphrase TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	);
	CREATE TABLE backup_jobs (
		id INTEGER PRIMARY KEY,
		app_id INTEGER REFERENCES apps(id) ON DELETE CASCADE,
		destination_id INTEGER NOT NULL REFERENCES backup_destinations(id) ON DELETE CASCADE,
		schedule TEXT NOT NULL,
		keep INTEGER NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 1,
		next_run_at INTEGER,
		created_at INTEGER NOT NULL
	);
	CREATE TABLE backups (
		id INTEGER PRIMARY KEY,
		app_id INTEGER REFERENCES apps(id) ON DELETE SET NULL,
		job_id INTEGER REFERENCES backup_jobs(id) ON DELETE SET NULL,
		destination_id INTEGER NOT NULL REFERENCES backup_destinations(id) ON DELETE CASCADE,
		project TEXT NOT NULL DEFAULT '',
		service TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL,
		object_key TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT 0,
		encrypted INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL,
		trigger TEXT NOT NULL,
		log TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		finished_at INTEGER
	);
	CREATE INDEX backups_app ON backups(app_id, id DESC);
	CREATE TABLE restores (
		id INTEGER PRIMARY KEY,
		app_id INTEGER REFERENCES apps(id) ON DELETE SET NULL,
		target_app_id INTEGER REFERENCES apps(id) ON DELETE SET NULL,
		destination_id INTEGER REFERENCES backup_destinations(id) ON DELETE SET NULL,
		object_key TEXT NOT NULL,
		status TEXT NOT NULL,
		log TEXT NOT NULL DEFAULT '',
		username TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		finished_at INTEGER
	);`,
	// v6 (SimplePanel 0.3): Git providers (GitHub Apps and GitLab), auto
	// deploys and pull request previews, SSH deploy keys, cron jobs.
	`CREATE TABLE git_providers (
		id INTEGER PRIMARY KEY,
		kind TEXT NOT NULL,
		name TEXT NOT NULL,
		base_url TEXT NOT NULL DEFAULT '',
		app_id INTEGER NOT NULL DEFAULT 0,
		slug TEXT NOT NULL DEFAULT '',
		client_id TEXT NOT NULL DEFAULT '',
		client_secret TEXT NOT NULL DEFAULT '',
		private_key TEXT NOT NULL DEFAULT '',
		token TEXT NOT NULL DEFAULT '',
		webhook_secret TEXT NOT NULL,
		owner TEXT NOT NULL DEFAULT '',
		html_url TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	);
	ALTER TABLE apps ADD COLUMN git_provider_id INTEGER REFERENCES git_providers(id) ON DELETE SET NULL;
	ALTER TABLE apps ADD COLUMN git_repo TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN auto_deploy INTEGER NOT NULL DEFAULT 1;
	ALTER TABLE apps ADD COLUMN previews INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE apps ADD COLUMN preview_env TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN parent_app_id INTEGER REFERENCES apps(id) ON DELETE CASCADE;
	ALTER TABLE apps ADD COLUMN pr_number INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE apps ADD COLUMN pr_title TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN pr_url TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN pr_comment_id TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN deploy_key TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN deploy_key_pub TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN ssh_known_hosts TEXT NOT NULL DEFAULT '';
	CREATE INDEX apps_parent ON apps(parent_app_id);
	CREATE INDEX apps_repo ON apps(git_provider_id, git_repo);
	ALTER TABLE deployments ADD COLUMN commit_sha TEXT NOT NULL DEFAULT '';
	ALTER TABLE deployments ADD COLUMN commit_msg TEXT NOT NULL DEFAULT '';

	CREATE TABLE cron_jobs (
		id INTEGER PRIMARY KEY,
		app_id INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		schedule TEXT NOT NULL,
		command TEXT NOT NULL,
		timeout INTEGER NOT NULL DEFAULT 3600,
		enabled INTEGER NOT NULL DEFAULT 1,
		next_run_at INTEGER,
		created_at INTEGER NOT NULL
	);
	CREATE INDEX cron_jobs_app ON cron_jobs(app_id);
	CREATE TABLE cron_runs (
		id INTEGER PRIMARY KEY,
		job_id INTEGER NOT NULL REFERENCES cron_jobs(id) ON DELETE CASCADE,
		status TEXT NOT NULL,
		trigger TEXT NOT NULL,
		exit_code INTEGER,
		output TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		finished_at INTEGER
	);
	CREATE INDEX cron_runs_job ON cron_runs(job_id, id DESC);

	ALTER TABLE api_tokens ADD COLUMN api_access INTEGER NOT NULL DEFAULT 0;`,
	// v7: per-launch logs. One row per Swarm task (container start), with
	// its logs copied in once it stops so they outlive Docker's task history.
	`CREATE TABLE app_runs (
		id INTEGER PRIMARY KEY,
		app_id INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
		task_id TEXT NOT NULL UNIQUE,
		number INTEGER NOT NULL,
		slot INTEGER NOT NULL DEFAULT 0,
		deployment_id INTEGER REFERENCES deployments(id) ON DELETE SET NULL,
		image TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL,
		message TEXT NOT NULL DEFAULT '',
		exit_code INTEGER,
		log TEXT NOT NULL DEFAULT '',
		log_bytes INTEGER NOT NULL DEFAULT 0,
		truncated INTEGER NOT NULL DEFAULT 0,
		archived INTEGER NOT NULL DEFAULT 0,
		started_at INTEGER NOT NULL,
		ended_at INTEGER
	);
	CREATE UNIQUE INDEX app_runs_number ON app_runs(app_id, number);`,

	// v8: database Query tab: per-user permission, the read-only user's
	// password, saved queries and history.
	`ALTER TABLE users ADD COLUMN db_query INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE apps ADD COLUMN query_password TEXT NOT NULL DEFAULT '';
	CREATE TABLE saved_queries (
		id INTEGER PRIMARY KEY,
		app_id INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
		user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
		username TEXT NOT NULL DEFAULT '',
		name TEXT NOT NULL,
		query TEXT NOT NULL,
		created_at INTEGER NOT NULL
	);
	CREATE INDEX saved_queries_app ON saved_queries(app_id);
	CREATE TABLE query_history (
		id INTEGER PRIMARY KEY,
		app_id INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		query TEXT NOT NULL,
		ok INTEGER NOT NULL,
		rows INTEGER NOT NULL DEFAULT 0,
		ms INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	);
	CREATE INDEX query_history_app_user ON query_history(app_id, user_id, id DESC);`,
	// v9: private container registry logins, chosen per app.
	`CREATE TABLE registries (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL UNIQUE COLLATE NOCASE,
		server TEXT NOT NULL,
		username TEXT NOT NULL,
		password TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	ALTER TABLE apps ADD COLUMN registry_id INTEGER REFERENCES registries(id) ON DELETE SET NULL;`,
	// v10: the port the app's image says it listens on (EXPOSE), found at
	// deploy time. Domains with port 0 route to it.
	`ALTER TABLE apps ADD COLUMN image_port INTEGER NOT NULL DEFAULT 0;`,
	// v11: public access to one-click databases through a TCP proxy
	// service. public_port 0 means off; the certificate is the proxy's.
	`ALTER TABLE apps ADD COLUMN public_port INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE apps ADD COLUMN public_allow TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN public_tls INTEGER NOT NULL DEFAULT 1;
	ALTER TABLE apps ADD COLUMN public_cert TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN public_key TEXT NOT NULL DEFAULT '';`,
	// v12: path-prefix domains. One host can send /api to one app and the
	// rest to another, so a host is unique together with its path now.
	`CREATE TABLE domains_new (
		id INTEGER PRIMARY KEY,
		app_id INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
		host TEXT NOT NULL,
		path TEXT NOT NULL DEFAULT '',
		strip_path INTEGER NOT NULL DEFAULT 0,
		port INTEGER NOT NULL,
		https INTEGER NOT NULL DEFAULT 1,
		UNIQUE(host, path)
	);
	INSERT INTO domains_new(id,app_id,host,port,https) SELECT id,app_id,host,port,https FROM domains;
	DROP TABLE domains;
	ALTER TABLE domains_new RENAME TO domains;
	CREATE INDEX domains_app ON domains(app_id);`,
	// v13: log shipping destinations (Grafana Loki, syslog, OTLP, HTTP).
	// secret is write-only: it never leaves the server except to its own
	// destination.
	`CREATE TABLE log_destinations (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL UNIQUE COLLATE NOCASE,
		kind TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 1,
		url TEXT NOT NULL,
		protocol TEXT NOT NULL DEFAULT '',
		auth TEXT NOT NULL DEFAULT 'none',
		username TEXT NOT NULL DEFAULT '',
		header TEXT NOT NULL DEFAULT '',
		secret TEXT NOT NULL DEFAULT '',
		tenant TEXT NOT NULL DEFAULT '',
		labels TEXT NOT NULL DEFAULT '',
		framing TEXT NOT NULL DEFAULT '',
		facility INTEGER NOT NULL DEFAULT 1,
		ca_cert TEXT NOT NULL DEFAULT '',
		all_apps INTEGER NOT NULL DEFAULT 1,
		app_ids TEXT NOT NULL DEFAULT '[]',
		builds INTEGER NOT NULL DEFAULT 1,
		cron INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);`,
	// v14: zero-downtime updates. health_check is "" (automatic), "http"
	// or "off"; health_start and stop_grace are seconds (0: default).
	`ALTER TABLE apps ADD COLUMN health_check TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN health_path TEXT NOT NULL DEFAULT '';
	ALTER TABLE apps ADD COLUMN health_start INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE apps ADD COLUMN stop_grace INTEGER NOT NULL DEFAULT 0;`,
	// v15: two-factor sign-in. totp_secret is set while enrolling;
	// totp_on says whether sign-in asks for a code. totp_last is the time
	// step of the last code used, so no code works twice.
	`ALTER TABLE users ADD COLUMN totp_secret TEXT NOT NULL DEFAULT '';
	ALTER TABLE users ADD COLUMN totp_on INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE users ADD COLUMN totp_last INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE backup_codes (
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		code_hash TEXT NOT NULL,
		PRIMARY KEY(user_id, code_hash)
	);`,
	// v16: the permission to open a shell in containers (off by default;
	// owners and admins always can).
	`ALTER TABLE users ADD COLUMN terminal INTEGER NOT NULL DEFAULT 0;`,
}

func (s *Store) migrate() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_version (v INTEGER NOT NULL)`); err != nil {
		return err
	}
	var v int
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(v),0) FROM schema_version`).Scan(&v); err != nil {
		return err
	}
	for i := v; i < len(migrations); i++ {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_version(v) VALUES (?)`, i+1); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func now() int64 { return time.Now().Unix() }

func mapErr(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil && containsUnique(err.Error()) {
		return ErrConflict
	}
	return err
}

func containsUnique(s string) bool {
	for i := 0; i+6 <= len(s); i++ {
		if s[i:i+6] == "UNIQUE" {
			return true
		}
	}
	return false
}

// RandomToken returns n random bytes hex-encoded.
func RandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// ---- Sessions ----
// Users, roles and invites live in users.go.

// CreateSession returns a new raw session token; only its hash is stored.
func (s *Store) CreateSession(ctx context.Context, userID int64, ttl time.Duration) (string, error) {
	tok := RandomToken(32)
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions(token_hash,user_id,expires_at) VALUES (?,?,?)`,
		hashToken(tok), userID, time.Now().Add(ttl).Unix())
	return tok, err
}

func (s *Store) SessionUser(ctx context.Context, token string) (*User, error) {
	return scanUser(s.db.QueryRowContext(ctx,
		`SELECT `+userCols+` FROM sessions s JOIN users u ON u.id=s.user_id
		 WHERE s.token_hash=? AND s.expires_at>?`, hashToken(token), now()))
}

func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash=?`, hashToken(token))
	return err
}

func (s *Store) DeleteUserSessions(ctx context.Context, userID int64, except string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=? AND token_hash<>?`, userID, hashToken(except))
	return err
}

func (s *Store) PruneSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at<=?`, now())
	return err
}

// KeepDeployments is how many finished deployments (with their build
// logs) are kept per app. Builds with auto-deploy can run many times a day,
// and each log can be large; without pruning the panel's database grows
// until the disk fills.
const KeepDeployments = 50

// PruneDeployments deletes all but the newest KeepDeployments finished
// deployments of each app.
func (s *Store) PruneDeployments(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM deployments WHERE finished_at IS NOT NULL AND id IN (
		SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY app_id ORDER BY id DESC) AS n FROM deployments) WHERE n > ?)`,
		KeepDeployments)
	return err
}

// ---- Settings ----

func (s *Store) Setting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// ---- Projects ----

type Project struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	CreatedAt int64  `json:"createdAt"`
}

func (s *Store) Projects(ctx context.Context) ([]Project, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,created_at FROM projects ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Project{}
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Name, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) Project(ctx context.Context, id int64) (*Project, error) {
	var p Project
	err := s.db.QueryRowContext(ctx, `SELECT id,name,created_at FROM projects WHERE id=?`, id).Scan(&p.ID, &p.Name, &p.CreatedAt)
	return &p, mapErr(err)
}

func (s *Store) CreateProject(ctx context.Context, name string) (*Project, error) {
	t := now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO projects(name,created_at) VALUES (?,?)`, name, t)
	if err != nil {
		return nil, mapErr(err)
	}
	id, _ := res.LastInsertId()
	return &Project{ID: id, Name: name, CreatedAt: t}, nil
}

func (s *Store) DeleteProject(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM projects WHERE id=?`, id)
	return err
}

// ---- Apps ----

type Volume struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type Port struct {
	Published uint32 `json:"published"`
	Target    uint32 `json:"target"`
	Protocol  string `json:"protocol"`
}

type App struct {
	ID           int64    `json:"id"`
	ProjectID    int64    `json:"projectId"`
	ProjectName  string   `json:"projectName"`
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`   // "app" | "postgres" | "mysql" | "mariadb" | "mongo" | "redis"
	Source       string   `json:"source"` // "image" | "git"
	Image        string   `json:"image"`
	GitURL       string   `json:"gitUrl"`
	GitBranch    string   `json:"gitBranch"`
	GitToken     string   `json:"-"`
	HasGitToken  bool     `json:"hasGitToken"`
	BuildPath    string   `json:"buildPath"`
	Dockerfile   string   `json:"dockerfile"`
	BuildType    string   `json:"buildType"` // "auto" | "dockerfile" | "static"
	BuildImage   string   `json:"buildImage"`
	BuildCommand string   `json:"buildCommand"`
	OutputDir    string   `json:"outputDir"`
	SPA          bool     `json:"spa"`
	Env          string   `json:"env"`
	Replicas     int      `json:"replicas"`
	CPULimit     float64  `json:"cpuLimit"`
	MemoryMB     int      `json:"memoryMb"`
	Command      string   `json:"command"`
	Volumes      []Volume `json:"volumes"`
	Ports        []Port   `json:"ports"`
	WebhookToken string   `json:"-"`
	AutoDomain   bool     `json:"autoDomain"` // gets <name>-<project>.<wildcard domain>
	HTTPPort     int      `json:"httpPort"`   // port the auto domain routes to; 0 = from domains or 80
	CreatedAt    int64    `json:"createdAt"`
	UpdatedAt    int64    `json:"updatedAt"`

	// Git integration (0.3). A linked app is connected to a GitHub App or
	// GitLab provider and a repository ("owner/name"); its clone token
	// comes from the provider.
	GitProviderID int64  `json:"gitProviderId"`
	GitRepo       string `json:"gitRepo"`
	AutoDeploy    bool   `json:"autoDeploy"` // deploy on push to the branch (linked apps)
	Previews      bool   `json:"previews"`   // deploy a preview for each pull request
	PreviewEnv    string `json:"previewEnv"` // KEY=value overrides for previews

	// Pull request previews are apps with a parent.
	ParentAppID int64  `json:"parentAppId"`
	PRNumber    int    `json:"prNumber"`
	PRTitle     string `json:"prTitle"`
	PRURL       string `json:"prUrl"`
	PRCommentID string `json:"-"`

	// SSH deploy key for git@ URLs. The private key never leaves the server.
	DeployKey     string `json:"-"`
	DeployKeyPub  string `json:"deployKeyPub"`
	SSHKnownHosts string `json:"-"`

	// RegistryID is the saved registry login used to pull a private image
	// (0: none).
	RegistryID int64 `json:"registryId"`

	// ImagePort is the port the deployed image declares with EXPOSE (0:
	// unknown or none). Domains with port 0 ("automatic") route to it.
	ImagePort int `json:"imagePort"`

	// Public access (databases only): the port the public proxy listens on
	// (0: off), allowed client addresses (CIDRs, one per line; empty:
	// anyone), whether unencrypted connections are refused, and the
	// proxy's TLS certificate and key.
	PublicPort  int    `json:"publicPort"`
	PublicAllow string `json:"publicAllow"`
	PublicTLS   bool   `json:"publicRequireTls"`
	PublicCert  string `json:"-"`
	PublicKey   string `json:"-"`

	// Zero-downtime updates: how SimplePanel tells Swarm a new version is
	// ready for traffic. HealthCheck is "" (automatic: the image's own
	// HEALTHCHECK, else wait for the domain ports to accept connections),
	// "http" (GET HealthPath must answer 2xx/3xx) or "off". HealthStart is
	// how long a new version may take to become ready and StopGrace how
	// long a stopping one gets to finish its requests, in seconds (0:
	// defaults).
	HealthCheck string `json:"healthCheck"`
	HealthPath  string `json:"healthPath"`
	HealthStart int    `json:"healthStart"`
	StopGrace   int    `json:"stopGrace"`
}

// RoutePort is the port a domain with the given port setting routes to:
// the port itself, or for 0 ("automatic") the image's port, else 80.
func (a *App) RoutePort(port int) int {
	if port > 0 {
		return port
	}
	if a.ImagePort > 0 {
		return a.ImagePort
	}
	return 80
}

// SetStaticBuild saves detected static site build settings.
func (s *Store) SetStaticBuild(ctx context.Context, appID int64, command, outputDir, image string, spa bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE apps SET build_command=?,output_dir=?,build_image=?,spa=? WHERE id=?`, command, outputDir, image, spa, appID)
	return err
}

// SetImagePort records the port an app's image declares.
func (s *Store) SetImagePort(ctx context.Context, appID int64, port int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE apps SET image_port=? WHERE id=?`, port, appID)
	return err
}

// SetPublicAccess saves a database's public access settings. port 0 turns
// it off; the certificate is kept so its fingerprint stays the same if it
// is turned on again.
func (s *Store) SetPublicAccess(ctx context.Context, appID int64, port int, allow string, requireTLS bool, cert, key string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE apps SET public_port=?,public_allow=?,public_tls=?,public_cert=?,public_key=? WHERE id=?`,
		port, allow, requireTLS, cert, key, appID)
	return err
}

// PublicPorts lists the public database ports in use, by app ID.
func (s *Store) PublicPorts(ctx context.Context) (map[int64]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, public_port FROM apps WHERE public_port > 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var p int
		if err := rows.Scan(&id, &p); err != nil {
			return nil, err
		}
		out[id] = p
	}
	return out, rows.Err()
}

// IsPreview reports whether the app is a pull request preview.
func (a *App) IsPreview() bool { return a.ParentAppID != 0 }

// ServiceName is the Swarm service name for the app. Names are limited to
// [a-z0-9-], so the underscore separator cannot be ambiguous.
func (a *App) ServiceName() string { return a.ProjectName + "_" + a.Name }

// IsDatabase reports whether the app is a one-click database.
func (a *App) IsDatabase() bool { return a.Kind != "" && a.Kind != "app" }

const appCols = `a.id,a.project_id,p.name,a.name,a.kind,a.source,a.image,a.git_url,a.git_branch,a.git_token,
	a.build_path,a.dockerfile,a.env,a.replicas,a.cpu_limit,a.memory_mb,a.command,a.volumes,a.ports,
	a.webhook_token,a.created_at,a.updated_at,a.build_type,a.build_image,a.build_command,a.output_dir,a.spa,
	a.auto_domain,a.http_port,COALESCE(a.git_provider_id,0),a.git_repo,a.auto_deploy,a.previews,a.preview_env,
	COALESCE(a.parent_app_id,0),a.pr_number,a.pr_title,a.pr_url,a.pr_comment_id,a.deploy_key,a.deploy_key_pub,a.ssh_known_hosts,
	COALESCE(a.registry_id,0),a.image_port,a.public_port,a.public_allow,a.public_tls,a.public_cert,a.public_key,
	a.health_check,a.health_path,a.health_start,a.stop_grace`

type scanner interface{ Scan(...any) error }

func scanApp(r scanner) (*App, error) {
	var a App
	var vols, ports string
	err := r.Scan(&a.ID, &a.ProjectID, &a.ProjectName, &a.Name, &a.Kind, &a.Source, &a.Image, &a.GitURL, &a.GitBranch,
		&a.GitToken, &a.BuildPath, &a.Dockerfile, &a.Env, &a.Replicas, &a.CPULimit, &a.MemoryMB, &a.Command,
		&vols, &ports, &a.WebhookToken, &a.CreatedAt, &a.UpdatedAt,
		&a.BuildType, &a.BuildImage, &a.BuildCommand, &a.OutputDir, &a.SPA, &a.AutoDomain, &a.HTTPPort,
		&a.GitProviderID, &a.GitRepo, &a.AutoDeploy, &a.Previews, &a.PreviewEnv,
		&a.ParentAppID, &a.PRNumber, &a.PRTitle, &a.PRURL, &a.PRCommentID, &a.DeployKey, &a.DeployKeyPub, &a.SSHKnownHosts, &a.RegistryID, &a.ImagePort,
		&a.PublicPort, &a.PublicAllow, &a.PublicTLS, &a.PublicCert, &a.PublicKey,
		&a.HealthCheck, &a.HealthPath, &a.HealthStart, &a.StopGrace)
	if err != nil {
		return nil, mapErr(err)
	}
	a.HasGitToken = a.GitToken != ""
	_ = json.Unmarshal([]byte(vols), &a.Volumes)
	_ = json.Unmarshal([]byte(ports), &a.Ports)
	if a.Volumes == nil {
		a.Volumes = []Volume{}
	}
	if a.Ports == nil {
		a.Ports = []Port{}
	}
	return &a, nil
}

func (s *Store) Apps(ctx context.Context, projectID int64) ([]App, error) {
	q := `SELECT ` + appCols + ` FROM apps a JOIN projects p ON p.id=a.project_id`
	args := []any{}
	if projectID > 0 {
		q += ` WHERE a.project_id=?`
		args = append(args, projectID)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY p.name, a.name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []App{}
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func (s *Store) App(ctx context.Context, id int64) (*App, error) {
	return scanApp(s.db.QueryRowContext(ctx, `SELECT `+appCols+` FROM apps a JOIN projects p ON p.id=a.project_id WHERE a.id=?`, id))
}

func (s *Store) AppByWebhook(ctx context.Context, token string) (*App, error) {
	return scanApp(s.db.QueryRowContext(ctx, `SELECT `+appCols+` FROM apps a JOIN projects p ON p.id=a.project_id WHERE a.webhook_token=?`, token))
}

func (s *Store) CreateApp(ctx context.Context, a *App) error {
	vols, _ := json.Marshal(a.Volumes)
	ports, _ := json.Marshal(a.Ports)
	t := now()
	a.WebhookToken = RandomToken(24)
	if a.Kind == "" {
		a.Kind = "app"
	}
	if a.BuildType == "" {
		a.BuildType = "auto"
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO apps(project_id,name,kind,source,image,git_url,git_branch,git_token,
		build_path,dockerfile,env,replicas,cpu_limit,memory_mb,command,volumes,ports,webhook_token,created_at,updated_at,
		build_type,build_image,build_command,output_dir,spa,auto_domain,http_port,
		git_provider_id,git_repo,auto_deploy,previews,preview_env,parent_app_id,pr_number,pr_title,pr_url,
		deploy_key,deploy_key_pub,ssh_known_hosts,registry_id,health_check,health_path,health_start,stop_grace)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.ProjectID, a.Name, a.Kind, a.Source, a.Image, a.GitURL, a.GitBranch, a.GitToken, a.BuildPath, a.Dockerfile,
		a.Env, a.Replicas, a.CPULimit, a.MemoryMB, a.Command, string(vols), string(ports), a.WebhookToken, t, t,
		a.BuildType, a.BuildImage, a.BuildCommand, a.OutputDir, a.SPA, a.AutoDomain, a.HTTPPort,
		nullID(a.GitProviderID), a.GitRepo, a.AutoDeploy, a.Previews, a.PreviewEnv, nullID(a.ParentAppID), a.PRNumber, a.PRTitle, a.PRURL,
		a.DeployKey, a.DeployKeyPub, a.SSHKnownHosts, nullID(a.RegistryID),
		a.HealthCheck, a.HealthPath, a.HealthStart, a.StopGrace)
	if err != nil {
		return mapErr(err)
	}
	a.ID, _ = res.LastInsertId()
	a.CreatedAt, a.UpdatedAt = t, t
	return nil
}

// UpdateApp saves all editable fields. The name and project are immutable.
func (s *Store) UpdateApp(ctx context.Context, a *App) error {
	vols, _ := json.Marshal(a.Volumes)
	ports, _ := json.Marshal(a.Ports)
	a.UpdatedAt = now()
	_, err := s.db.ExecContext(ctx, `UPDATE apps SET source=?,image=?,git_url=?,git_branch=?,git_token=?,build_path=?,
		dockerfile=?,env=?,replicas=?,cpu_limit=?,memory_mb=?,command=?,volumes=?,ports=?,updated_at=?,
		build_type=?,build_image=?,build_command=?,output_dir=?,spa=?,auto_domain=?,http_port=?,
		git_provider_id=?,git_repo=?,auto_deploy=?,previews=?,preview_env=?,pr_title=?,pr_url=?,pr_comment_id=?,
		deploy_key=?,deploy_key_pub=?,ssh_known_hosts=?,registry_id=?,
		health_check=?,health_path=?,health_start=?,stop_grace=? WHERE id=?`,
		a.Source, a.Image, a.GitURL, a.GitBranch, a.GitToken, a.BuildPath, a.Dockerfile, a.Env, a.Replicas,
		a.CPULimit, a.MemoryMB, a.Command, string(vols), string(ports), a.UpdatedAt,
		orAuto(a.BuildType), a.BuildImage, a.BuildCommand, a.OutputDir, a.SPA, a.AutoDomain, a.HTTPPort,
		nullID(a.GitProviderID), a.GitRepo, a.AutoDeploy, a.Previews, a.PreviewEnv, a.PRTitle, a.PRURL, a.PRCommentID,
		a.DeployKey, a.DeployKeyPub, a.SSHKnownHosts, nullID(a.RegistryID),
		a.HealthCheck, a.HealthPath, a.HealthStart, a.StopGrace, a.ID)
	return mapErr(err)
}

// nullID stores 0 as NULL, for optional foreign keys.
func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// AppsByRepo lists the non-preview apps linked to a repository of a Git
// provider. Repository names compare case-insensitively.
func (s *Store) AppsByRepo(ctx context.Context, providerID int64, repo string) ([]App, error) {
	return s.queryApps(ctx, ` WHERE a.git_provider_id=? AND lower(a.git_repo)=lower(?) AND a.parent_app_id IS NULL ORDER BY a.id`, providerID, repo)
}

// Previews lists an app's pull request previews.
func (s *Store) Previews(ctx context.Context, parentID int64) ([]App, error) {
	return s.queryApps(ctx, ` WHERE a.parent_app_id=? ORDER BY a.pr_number`, parentID)
}

// Preview finds the preview of a pull request.
func (s *Store) Preview(ctx context.Context, parentID int64, pr int) (*App, error) {
	return scanApp(s.db.QueryRowContext(ctx, `SELECT `+appCols+` FROM apps a JOIN projects p ON p.id=a.project_id
		WHERE a.parent_app_id=? AND a.pr_number=?`, parentID, pr))
}

// CreatePreview stores a pull request preview of a.
func (s *Store) CreatePreview(ctx context.Context, a *App, parentID int64, pr int) error {
	a.ParentAppID, a.PRNumber = parentID, pr
	return s.CreateApp(ctx, a)
}

func (s *Store) queryApps(ctx context.Context, where string, args ...any) ([]App, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+appCols+` FROM apps a JOIN projects p ON p.id=a.project_id`+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []App{}
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// AppByName finds an app by project and app name.
func (s *Store) AppByName(ctx context.Context, project, name string) (*App, error) {
	return scanApp(s.db.QueryRowContext(ctx, `SELECT `+appCols+` FROM apps a JOIN projects p ON p.id=a.project_id
		WHERE p.name=? AND a.name=?`, project, name))
}

func (s *Store) RotateWebhook(ctx context.Context, id int64) (string, error) {
	tok := RandomToken(24)
	_, err := s.db.ExecContext(ctx, `UPDATE apps SET webhook_token=? WHERE id=?`, tok, id)
	return tok, err
}

func (s *Store) DeleteApp(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM apps WHERE id=?`, id)
	return err
}

// ---- Domains ----

type Domain struct {
	ID    int64  `json:"id"`
	AppID int64  `json:"appId"`
	Host  string `json:"host"`
	// Path, when set ("/api"), sends only that path and what is under it to
	// the app; "" is the whole host. Longer paths win over shorter ones.
	Path string `json:"path"`
	// StripPath removes Path before the request reaches the app, so the app
	// sees /users instead of /api/users.
	StripPath bool `json:"stripPath"`
	Port      int  `json:"port"`
	HTTPS     bool `json:"https"`
}

// Label is the domain as people write it: "example.com/api".
func (d Domain) Label() string { return d.Host + d.Path }

// DomainRoute is a domain joined with its app's service name, for the proxy.
type DomainRoute struct {
	Domain
	Service string
}

func (s *Store) Domains(ctx context.Context, appID int64) ([]Domain, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,app_id,host,path,strip_path,port,https FROM domains WHERE app_id=? ORDER BY host,path`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Domain{}
	for rows.Next() {
		var d Domain
		if err := rows.Scan(&d.ID, &d.AppID, &d.Host, &d.Path, &d.StripPath, &d.Port, &d.HTTPS); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) AllRoutes(ctx context.Context) ([]DomainRoute, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT d.id,d.app_id,d.host,d.path,d.strip_path,CASE WHEN d.port>0 THEN d.port WHEN a.image_port>0 THEN a.image_port ELSE 80 END,d.https,p.name||'_'||a.name
		FROM domains d JOIN apps a ON a.id=d.app_id JOIN projects p ON p.id=a.project_id ORDER BY d.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DomainRoute{}
	for rows.Next() {
		var d DomainRoute
		if err := rows.Scan(&d.ID, &d.AppID, &d.Host, &d.Path, &d.StripPath, &d.Port, &d.HTTPS, &d.Service); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) CreateDomain(ctx context.Context, d *Domain) error {
	res, err := s.db.ExecContext(ctx, `INSERT INTO domains(app_id,host,path,strip_path,port,https) VALUES (?,?,?,?,?,?)`, d.AppID, d.Host, d.Path, d.StripPath, d.Port, d.HTTPS)
	if err != nil {
		return mapErr(err)
	}
	d.ID, _ = res.LastInsertId()
	return nil
}

func (s *Store) Domain(ctx context.Context, id int64) (*Domain, error) {
	var d Domain
	err := s.db.QueryRowContext(ctx, `SELECT id,app_id,host,path,strip_path,port,https FROM domains WHERE id=?`, id).
		Scan(&d.ID, &d.AppID, &d.Host, &d.Path, &d.StripPath, &d.Port, &d.HTTPS)
	return &d, mapErr(err)
}

// SetDomainPort changes the app port a domain routes to (0: automatic).
func (s *Store) SetDomainPort(ctx context.Context, id int64, port int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE domains SET port=? WHERE id=?`, port, id)
	return err
}

// SetDomainStripPath sets whether a path domain removes its path before
// forwarding.
func (s *Store) SetDomainStripPath(ctx context.Context, id int64, strip bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE domains SET strip_path=? WHERE id=?`, strip, id)
	return err
}

func (s *Store) DeleteDomain(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM domains WHERE id=?`, id)
	return err
}

// ---- Deployments ----

type Deployment struct {
	ID         int64  `json:"id"`
	AppID      int64  `json:"appId"`
	Status     string `json:"status"` // queued|running|succeeded|failed
	Trigger    string `json:"trigger"`
	Image      string `json:"image"`
	CommitSHA  string `json:"commitSha"`
	CommitMsg  string `json:"commitMsg"`
	Log        string `json:"log,omitempty"`
	CreatedAt  int64  `json:"createdAt"`
	FinishedAt *int64 `json:"finishedAt"`
}

func (s *Store) CreateDeployment(ctx context.Context, appID int64, trigger string) (*Deployment, error) {
	t := now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO deployments(app_id,status,trigger,created_at) VALUES (?,?,?,?)`,
		appID, "queued", trigger, t)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &Deployment{ID: id, AppID: appID, Status: "queued", Trigger: trigger, CreatedAt: t}, nil
}

func (s *Store) UpdateDeployment(ctx context.Context, id int64, status, image, log string, finished bool) error {
	var fin any
	if finished {
		fin = now()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE deployments SET status=?,image=?,log=?,finished_at=COALESCE(?,finished_at) WHERE id=?`,
		status, image, log, fin, id)
	return err
}

func (s *Store) Deployments(ctx context.Context, appID int64, limit int) ([]Deployment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,app_id,status,trigger,image,commit_sha,commit_msg,created_at,finished_at
		FROM deployments WHERE app_id=? ORDER BY id DESC LIMIT ?`, appID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Deployment{}
	for rows.Next() {
		var d Deployment
		if err := rows.Scan(&d.ID, &d.AppID, &d.Status, &d.Trigger, &d.Image, &d.CommitSHA, &d.CommitMsg, &d.CreatedAt, &d.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) Deployment(ctx context.Context, id int64) (*Deployment, error) {
	var d Deployment
	err := s.db.QueryRowContext(ctx, `SELECT id,app_id,status,trigger,image,commit_sha,commit_msg,log,created_at,finished_at FROM deployments WHERE id=?`, id).
		Scan(&d.ID, &d.AppID, &d.Status, &d.Trigger, &d.Image, &d.CommitSHA, &d.CommitMsg, &d.Log, &d.CreatedAt, &d.FinishedAt)
	return &d, mapErr(err)
}

// SetDeploymentCommit records the commit a deployment built.
func (s *Store) SetDeploymentCommit(ctx context.Context, id int64, sha, msg string) error {
	if len(msg) > 200 {
		msg = msg[:200]
	}
	_, err := s.db.ExecContext(ctx, `UPDATE deployments SET commit_sha=?, commit_msg=? WHERE id=?`, sha, msg, id)
	return err
}

// FailStaleDeployments marks deployments interrupted by a restart as failed.
func (s *Store) FailStaleDeployments(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE deployments SET status='failed', log=log||char(10)||'[interrupted: SimplePanel restarted]'||char(10),
		finished_at=? WHERE status IN ('queued','running')`, now())
	return err
}

func orAuto(s string) string {
	if s == "" {
		return "auto"
	}
	return s
}

package store

import (
	"context"
	"encoding/json"
	"slices"
)

// LogDestination is somewhere SimplePanel sends service logs to: Grafana
// Loki, a syslog server, an OpenTelemetry (OTLP) collector, or any HTTP
// endpoint that takes JSON. Secret (a password, API key or header value)
// is write-only: it is never sent to the browser, the API, MCP, exports
// or logs, only to the destination itself.
type LogDestination struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	Kind      string  `json:"kind"` // "loki" | "syslog" | "otlp" | "http"
	Enabled   bool    `json:"enabled"`
	URL       string  `json:"url"`      // endpoint URL; for syslog host:port
	Protocol  string  `json:"protocol"` // syslog: "udp" | "tcp" | "tls"
	Auth      string  `json:"auth"`     // "none" | "basic" | "bearer" | "header"
	Username  string  `json:"username"` // basic auth
	Header    string  `json:"header"`   // auth "header": the header's name
	Secret    string  `json:"-"`
	Tenant    string  `json:"tenant"`   // Loki X-Scope-OrgID
	Labels    string  `json:"labels"`   // extra labels/attributes, "key=value" per line
	Framing   string  `json:"framing"`  // syslog over TCP/TLS: "octet" | "newline"
	Facility  int     `json:"facility"` // syslog facility (1 = user, 16-23 = local0-7)
	CACert    string  `json:"caCert"`   // extra CA certificate (PEM) to trust
	AllApps   bool    `json:"allApps"`
	AppIDs    []int64 `json:"appIds"`
	Builds    bool    `json:"builds"`
	Cron      bool    `json:"cron"`
	CreatedAt int64   `json:"createdAt"`
	UpdatedAt int64   `json:"updatedAt"`
}

// HasSecret reports whether a secret is saved.
func (d *LogDestination) HasSecret() bool { return d.Secret != "" }

// WantsApp reports whether the destination takes logs from an app. A
// preview follows its parent app.
func (d *LogDestination) WantsApp(appID, parentID int64) bool {
	if !d.Enabled {
		return false
	}
	if d.AllApps {
		return true
	}
	return slices.Contains(d.AppIDs, appID) || (parentID != 0 && slices.Contains(d.AppIDs, parentID))
}

const logDestCols = `id,name,kind,enabled,url,protocol,auth,username,header,secret,tenant,labels,framing,facility,ca_cert,all_apps,app_ids,builds,cron,created_at,updated_at`

func scanLogDest(r scanner) (*LogDestination, error) {
	var d LogDestination
	var ids string
	if err := r.Scan(&d.ID, &d.Name, &d.Kind, &d.Enabled, &d.URL, &d.Protocol, &d.Auth, &d.Username, &d.Header, &d.Secret,
		&d.Tenant, &d.Labels, &d.Framing, &d.Facility, &d.CACert, &d.AllApps, &ids, &d.Builds, &d.Cron, &d.CreatedAt, &d.UpdatedAt); err != nil {
		return nil, mapErr(err)
	}
	_ = json.Unmarshal([]byte(ids), &d.AppIDs)
	if d.AppIDs == nil {
		d.AppIDs = []int64{}
	}
	return &d, nil
}

// LogDestinations lists the log destinations by name.
func (s *Store) LogDestinations(ctx context.Context) ([]LogDestination, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+logDestCols+` FROM log_destinations ORDER BY name COLLATE NOCASE, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LogDestination{}
	for rows.Next() {
		d, err := scanLogDest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func (s *Store) LogDestination(ctx context.Context, id int64) (*LogDestination, error) {
	return scanLogDest(s.db.QueryRowContext(ctx, `SELECT `+logDestCols+` FROM log_destinations WHERE id=?`, id))
}

func appIDsJSON(ids []int64) string {
	if ids == nil {
		ids = []int64{}
	}
	b, _ := json.Marshal(ids)
	return string(b)
}

func (s *Store) CreateLogDestination(ctx context.Context, d *LogDestination) error {
	d.CreatedAt = now()
	d.UpdatedAt = d.CreatedAt
	res, err := s.db.ExecContext(ctx, `INSERT INTO log_destinations(name,kind,enabled,url,protocol,auth,username,header,secret,tenant,labels,framing,facility,ca_cert,all_apps,app_ids,builds,cron,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.Name, d.Kind, d.Enabled, d.URL, d.Protocol, d.Auth, d.Username, d.Header, d.Secret, d.Tenant, d.Labels, d.Framing, d.Facility, d.CACert,
		d.AllApps, appIDsJSON(d.AppIDs), d.Builds, d.Cron, d.CreatedAt, d.UpdatedAt)
	if err != nil {
		return mapErr(err)
	}
	d.ID, _ = res.LastInsertId()
	return nil
}

// UpdateLogDestination saves every field, including the secret (callers
// keep the old one when the user leaves it blank).
func (s *Store) UpdateLogDestination(ctx context.Context, d *LogDestination) error {
	d.UpdatedAt = now()
	_, err := s.db.ExecContext(ctx, `UPDATE log_destinations SET name=?,kind=?,enabled=?,url=?,protocol=?,auth=?,username=?,header=?,secret=?,tenant=?,labels=?,framing=?,facility=?,ca_cert=?,all_apps=?,app_ids=?,builds=?,cron=?,updated_at=? WHERE id=?`,
		d.Name, d.Kind, d.Enabled, d.URL, d.Protocol, d.Auth, d.Username, d.Header, d.Secret, d.Tenant, d.Labels, d.Framing, d.Facility, d.CACert,
		d.AllApps, appIDsJSON(d.AppIDs), d.Builds, d.Cron, d.UpdatedAt, d.ID)
	return mapErr(err)
}

func (s *Store) DeleteLogDestination(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM log_destinations WHERE id=?`, id)
	return err
}

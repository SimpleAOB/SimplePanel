package api

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/SimpleAOB/SimplePanel/internal/logship"
	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// Log shipping. Owners and admins add destinations under Settings > Log
// shipping: Grafana Loki, syslog (UDP, TCP or TLS), OpenTelemetry (OTLP
// over HTTP) or any HTTP endpoint that takes JSON. Each one takes the logs
// of every service or of the services picked for it, optionally with build
// logs and cron output. Secrets (passwords, API keys, header values) are
// write-only, like registry tokens: no API response, export or MCP tool
// returns them.

// UseLogShipping attaches the log shipper.
func (s *Server) UseLogShipping(ls *logship.Shipper) *Server {
	s.ships = ls
	return s
}

type logDestInput struct {
	Name     string  `json:"name"`
	Kind     string  `json:"kind"`
	Enabled  *bool   `json:"enabled"`
	URL      string  `json:"url"`
	Protocol string  `json:"protocol"`
	Auth     string  `json:"auth"`
	Username string  `json:"username"`
	Header   string  `json:"header"`
	Secret   string  `json:"secret"` // blank on update: keep the saved one
	Tenant   string  `json:"tenant"`
	Labels   string  `json:"labels"`
	Framing  string  `json:"framing"`
	Facility *int    `json:"facility"`
	CACert   string  `json:"caCert"`
	AllApps  *bool   `json:"allApps"`
	AppIDs   []int64 `json:"appIds"`
	Builds   *bool   `json:"builds"`
	Cron     *bool   `json:"cron"`
}

var (
	headerNameRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,100}$`)
	lokiLabelRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	attrKeyRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.\-]{0,63}$`)
)

func printable(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) < 0
}

// internalHost reports whether a host is on this server or a private
// network: a Docker service name, localhost, or a private IP address.
// Credentials may only go there over plain HTTP.
func internalHost(h string) bool {
	if h == "localhost" || !strings.Contains(h, ".") {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
	}
	return strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".local")
}

func (in *logDestInput) apply(d *store.LogDestination) error {
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 60 || !printable(name) {
		return errors.New("give the destination a name of up to 60 characters")
	}
	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		kind = d.Kind
	}
	switch kind {
	case "loki", "syslog", "otlp", "http":
	default:
		return errors.New("pick a destination type: Loki, syslog, OpenTelemetry or HTTP")
	}
	raw := strings.TrimSpace(in.URL)
	auth := strings.TrimSpace(in.Auth)
	if auth == "" {
		auth = "none"
	}
	d.Protocol, d.Framing, d.Header, d.Tenant = "", "", "", ""
	if kind == "syslog" {
		host, port, err := net.SplitHostPort(raw)
		p, perr := strconv.Atoi(port)
		if err != nil || host == "" || perr != nil || p < 1 || p > 65535 || strings.ContainsAny(host, "/ ") {
			return errors.New("enter the syslog server as host:port, for example logs.example.com:6514")
		}
		switch in.Protocol {
		case "udp", "tcp", "tls":
			d.Protocol = in.Protocol
		case "":
			d.Protocol = "tls"
		default:
			return errors.New("pick UDP, TCP or TLS for syslog")
		}
		switch in.Framing {
		case "", "octet":
			d.Framing = "octet"
		case "newline":
			d.Framing = "newline"
		default:
			return errors.New("framing must be octet counting or newline")
		}
		fac := 1
		if in.Facility != nil {
			fac = *in.Facility
		}
		if fac < 0 || fac > 23 {
			return errors.New("the syslog facility must be between 0 and 23")
		}
		d.Facility = fac
		auth = "none" // syslog has no sign-in; use TLS
	} else {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || len(raw) > 2000 {
			return errors.New("enter the full URL, starting with https://")
		}
		if u.User != nil {
			return errors.New("leave the username and password out of the URL; use the sign-in fields")
		}
		if u.Fragment != "" {
			return errors.New("the URL can't contain #")
		}
		switch auth {
		case "none", "basic", "bearer":
		case "header":
			if kind == "loki" {
				return errors.New("Loki signs in with a username and password or a token")
			}
			h := strings.TrimSpace(in.Header)
			if !headerNameRe.MatchString(h) {
				return errors.New("enter the name of the header that carries the key, for example X-Api-Key")
			}
			switch strings.ToLower(h) {
			case "host", "content-type", "content-length", "transfer-encoding", "connection", "user-agent":
				return fmt.Errorf("SimplePanel sets the %s header itself", h)
			}
			d.Header = h
		default:
			return errors.New("pick how to sign in: none, username and password, token or a custom header")
		}
		if auth != "none" && u.Scheme == "http" && !internalHost(u.Hostname()) {
			return errors.New("use an https:// URL: SimplePanel won't send credentials unencrypted over the internet")
		}
		if kind == "loki" {
			t := strings.TrimSpace(in.Tenant)
			if len(t) > 200 || !printable(t) || strings.ContainsAny(t, " ") {
				return errors.New("the tenant ID looks invalid")
			}
			d.Tenant = t
		}
		d.Facility = 1
	}
	user := strings.TrimSpace(in.Username)
	if auth == "basic" {
		if user == "" || len(user) > 200 || !printable(user) || strings.Contains(user, ":") {
			return errors.New("enter the username (for Grafana Cloud, the numeric user ID)")
		}
	} else {
		user = ""
	}
	sec := strings.TrimSpace(in.Secret)
	if len(sec) > 4096 || !printable(sec) {
		return errors.New("the password or key looks invalid")
	}
	if auth == "none" {
		d.Secret = ""
	} else if sec != "" {
		d.Secret = sec
	} else if d.Secret == "" || d.Auth != auth {
		return errors.New("enter the password, token or key")
	}
	labels := strings.TrimSpace(in.Labels)
	if len(labels) > 4000 || !printable(strings.ReplaceAll(labels, "\n", "")) {
		return errors.New("the labels look invalid")
	}
	n := 0
	for _, line := range strings.FieldsFunc(labels, func(r rune) bool { return r == '\n' || r == ',' }) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		re := attrKeyRe
		if kind == "loki" {
			re = lokiLabelRe
		}
		if !ok || !re.MatchString(k) || len(v) > 200 {
			return fmt.Errorf("write each label as key=value (letters, digits and _); %q isn't", strings.TrimSpace(line))
		}
		if n++; n > 20 {
			return errors.New("add at most 20 labels")
		}
	}
	if kind == "syslog" {
		labels = ""
	}
	ca := strings.TrimSpace(in.CACert)
	if ca != "" {
		if len(ca) > 64<<10 || !validPEMCert(ca) {
			return errors.New("the CA certificate must be a PEM certificate (-----BEGIN CERTIFICATE-----)")
		}
	}
	d.Name, d.Kind, d.URL, d.Auth, d.Username, d.Labels, d.CACert = name, kind, raw, auth, user, labels, ca
	if in.Enabled != nil {
		d.Enabled = *in.Enabled
	}
	if in.AllApps != nil {
		d.AllApps = *in.AllApps
	}
	if in.AppIDs != nil {
		ids := []int64{}
		for _, id := range in.AppIDs {
			if id > 0 && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if len(ids) > 1000 {
			return errors.New("pick at most 1000 services")
		}
		d.AppIDs = ids
	}
	if in.Builds != nil {
		d.Builds = *in.Builds
	}
	if in.Cron != nil {
		d.Cron = *in.Cron
	}
	return nil
}

func validPEMCert(s string) bool {
	rest := []byte(s)
	found := false
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			return false
		}
		if _, err := x509.ParseCertificate(b.Bytes); err != nil {
			return false
		}
		found = true
	}
	return found
}

// destHost is where a destination's secret goes: changing it means the
// secret has to be entered again.
func destHost(d *store.LogDestination) string {
	if d.Kind == "syslog" {
		h, _, _ := net.SplitHostPort(d.URL)
		return strings.ToLower(h)
	}
	if u, err := url.Parse(d.URL); err == nil {
		return strings.ToLower(u.Host)
	}
	return d.URL
}

// logDestView is what the API shows of a destination: never the secret.
func (s *Server) logDestView(d *store.LogDestination, st map[int64]logship.Status) map[string]any {
	status, ok := st[d.ID]
	if !d.Enabled {
		status = logship.Status{State: "off"}
	} else if !ok {
		status = logship.Status{State: "waiting"}
	}
	return map[string]any{
		"id": d.ID, "name": d.Name, "kind": d.Kind, "enabled": d.Enabled, "url": d.URL, "endpoint": logship.EndpointURL(d.Kind, d.URL),
		"protocol": d.Protocol, "auth": d.Auth, "username": d.Username, "header": d.Header, "hasSecret": d.HasSecret(),
		"tenant": d.Tenant, "labels": d.Labels, "framing": d.Framing, "facility": d.Facility, "caCert": d.CACert,
		"allApps": d.AllApps, "appIds": d.AppIDs, "builds": d.Builds, "cron": d.Cron, "updatedAt": d.UpdatedAt, "status": status,
	}
}

func (s *Server) shipStatuses() map[int64]logship.Status {
	if s.ships == nil {
		return nil
	}
	return s.ships.Statuses()
}

func (s *Server) listLogDests(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	ds, err := s.store.LogDestinations(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	st := s.shipStatuses()
	out := make([]map[string]any, len(ds))
	for i := range ds {
		out[i] = s.logDestView(&ds[i], st)
	}
	writeJSON(w, 200, out)
}

// loadLogDest loads the destination named by {id}, or a new one with the
// defaults when there is no id.
func (s *Server) loadLogDest(w http.ResponseWriter, r *http.Request) (*store.LogDestination, bool) {
	if r.PathValue("id") == "" {
		return &store.LogDestination{Enabled: true, AllApps: true, Builds: true, Cron: true, Facility: 1, AppIDs: []int64{}}, true
	}
	id, ok := pathID(r)
	if !ok {
		writeErr(w, 400, "bad id")
		return nil, false
	}
	d, err := s.store.LogDestination(r.Context(), id)
	if err != nil {
		s.storeErr(w, err)
		return nil, false
	}
	return d, true
}

func (s *Server) applyLogDest(w http.ResponseWriter, d *store.LogDestination, in *logDestInput) bool {
	prevHost, prevKind := destHost(d), d.Kind
	if err := in.apply(d); err != nil {
		writeErr(w, 400, err.Error())
		return false
	}
	if d.ID != 0 && d.Secret != "" && strings.TrimSpace(in.Secret) == "" && (destHost(d) != prevHost || d.Kind != prevKind) {
		// Never send a secret to a server it wasn't entered for.
		writeErr(w, 400, "enter the password or key again when changing the address or type")
		return false
	}
	return true
}

func (s *Server) saveLogDest(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	d, ok := s.loadLogDest(w, r)
	if !ok {
		return
	}
	var in logDestInput
	if !readJSON(w, r, &in) || !s.applyLogDest(w, d, &in) {
		return
	}
	var err error
	code := 200
	if d.ID == 0 {
		err, code = s.store.CreateLogDestination(r.Context(), d), 201
	} else {
		err = s.store.UpdateLogDestination(r.Context(), d)
	}
	if errors.Is(err, store.ErrConflict) {
		writeErr(w, 409, "a log destination with that name already exists")
		return
	}
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if s.ships != nil {
		s.ships.Reload()
	}
	writeJSON(w, code, s.logDestView(d, s.shipStatuses()))
}

// testLogDest sends one test line with the form's settings, without saving
// them. With an id and a blank secret it uses the saved secret.
func (s *Server) testLogDest(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	var in struct {
		logDestInput
		ID int64 `json:"id"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	d := &store.LogDestination{Facility: 1}
	if in.ID > 0 {
		var err error
		if d, err = s.store.LogDestination(r.Context(), in.ID); err != nil {
			s.storeErr(w, err)
			return
		}
	}
	if strings.TrimSpace(in.Name) == "" {
		in.Name = "test"
	}
	if !s.applyLogDest(w, d, &in.logDestInput) {
		return
	}
	if s.ships == nil {
		writeErr(w, 503, "log shipping isn't running")
		return
	}
	if err := s.ships.Test(r.Context(), d, u.Username); err != nil {
		msg := err.Error()
		if d.Secret != "" {
			msg = strings.ReplaceAll(msg, d.Secret, "********")
		}
		writeErr(w, 400, "sending a test message failed: "+msg)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) deleteLogDest(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	d, ok := s.loadLogDest(w, r)
	if !ok || d.ID == 0 {
		return
	}
	if err := s.store.DeleteLogDestination(r.Context(), d.ID); err != nil {
		s.storeErr(w, err)
		return
	}
	if s.ships != nil {
		s.ships.Reload()
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// appLogShipping lists the destinations and whether each takes this
// service's logs, for the service's settings page.
func (s *Server) appLogShipping(w http.ResponseWriter, r *http.Request, u *store.User) {
	a, ok := s.loadApp(w, r, u, store.LevelView)
	if !ok {
		return
	}
	ds, err := s.store.LogDestinations(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []map[string]any{}
	for _, d := range ds {
		out = append(out, map[string]any{
			"id": d.ID, "name": d.Name, "kind": d.Kind, "enabled": d.Enabled, "allApps": d.AllApps,
			"included": d.AllApps || slices.Contains(d.AppIDs, a.ID), "viaParent": !d.AllApps && a.ParentAppID != 0 && slices.Contains(d.AppIDs, a.ParentAppID),
		})
	}
	writeJSON(w, 200, map[string]any{"destinations": out, "canEdit": u.IsAdmin()})
}

// setAppLogShipping adds this service to a destination's picked services
// or removes it.
func (s *Server) setAppLogShipping(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	a, ok := s.loadApp(w, r, u, store.LevelView)
	if !ok {
		return
	}
	var in struct {
		DestinationID int64 `json:"destinationId"`
		Include       bool  `json:"include"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	d, err := s.store.LogDestination(r.Context(), in.DestinationID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if d.AllApps {
		writeErr(w, 400, "this destination takes every service's logs; change it under Settings > Log shipping")
		return
	}
	ids := slices.DeleteFunc(slices.Clone(d.AppIDs), func(id int64) bool { return id == a.ID })
	if in.Include {
		ids = append(ids, a.ID)
	}
	d.AppIDs = ids
	if err := s.store.UpdateLogDestination(r.Context(), d); err != nil {
		s.storeErr(w, err)
		return
	}
	if s.ships != nil {
		s.ships.Reload()
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

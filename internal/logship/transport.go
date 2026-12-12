package logship

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// transport delivers one batch to a destination.
type transport interface {
	send(ctx context.Context, batch []Entry) error
	close()
}

// permanentError is a rejection that retrying won't fix (a bad request or
// wrong credentials): the batch is dropped instead of retried.
type permanentError struct{ error }

func tlsConfig(d *store.LogDestination, serverName string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: serverName}
	if strings.TrimSpace(d.CACert) != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(d.CACert)) {
			return nil, errors.New("the CA certificate is not a valid PEM certificate")
		}
		cfg.RootCAs = pool
	}
	return cfg, nil
}

func newTransport(d *store.LogDestination, host string) (transport, error) {
	switch d.Kind {
	case "loki", "otlp", "http":
		return newHTTPTransport(d, host)
	case "syslog":
		return newSyslogTransport(d, host)
	}
	return nil, fmt.Errorf("unknown destination type %q", d.Kind)
}

// ---- HTTP (Loki, OTLP, JSON) ----

type httpTransport struct {
	d      store.LogDestination
	url    string
	host   string
	extra  [][2]string
	client *http.Client
	encode func([]Entry, string, [][2]string) ([]byte, error)
}

// EndpointURL is the URL a destination posts to: the push path is added
// when the user gave only the server's address.
func EndpointURL(kind, raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	p := strings.TrimRight(u.Path, "/")
	switch kind {
	case "loki":
		if !strings.HasSuffix(p, "/loki/api/v1/push") {
			p += "/loki/api/v1/push"
		}
	case "otlp":
		if !strings.HasSuffix(p, "/v1/logs") {
			p += "/v1/logs"
		}
	default:
		return u.String()
	}
	u.Path = p
	return u.String()
}

func newHTTPTransport(d *store.LogDestination, host string) (*httpTransport, error) {
	u, err := url.Parse(d.URL)
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns, tr.MaxIdleConnsPerHost = 2, 2
	if tr.TLSClientConfig, err = tlsConfig(d, u.Hostname()); err != nil {
		return nil, err
	}
	t := &httpTransport{d: *d, url: EndpointURL(d.Kind, d.URL), host: host, extra: parseLabels(d.Labels),
		client: &http.Client{Transport: tr, Timeout: 20 * time.Second,
			// Never follow a redirect: it could carry the credentials elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	switch d.Kind {
	case "loki":
		t.encode = encodeLoki
	case "otlp":
		t.encode = encodeOTLP
	default:
		t.encode = encodeJSON
	}
	return t, nil
}

func (t *httpTransport) send(ctx context.Context, batch []Entry) error {
	body, err := t.encode(batch, t.host, t.extra)
	if err != nil {
		return permanentError{err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return permanentError{err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "SimplePanel-logs")
	switch t.d.Auth {
	case "basic":
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(t.d.Username+":"+t.d.Secret)))
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+t.d.Secret)
	case "header":
		req.Header.Set(t.d.Header, t.d.Secret)
	}
	if t.d.Kind == "loki" && t.d.Tenant != "" {
		req.Header.Set("X-Scope-OrgID", t.d.Tenant)
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return t.redact(err)
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode < 300 {
		return nil
	}
	e := fmt.Errorf("%s answered HTTP %d: %s", req.URL.Host, resp.StatusCode, strings.TrimSpace(t.scrub(string(msg))))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return permanentError{fmt.Errorf("%s redirected the request (HTTP %d); enter the final URL", req.URL.Host, resp.StatusCode)}
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 408 && resp.StatusCode != 429 {
		return permanentError{e}
	}
	return e
}

// scrub removes the secret from text a server sent back.
func (t *httpTransport) scrub(s string) string {
	if t.d.Secret != "" {
		s = strings.ReplaceAll(s, t.d.Secret, "********")
	}
	return s
}

func (t *httpTransport) redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // drop the URL: it is shown elsewhere and may carry a query token
	}
	return errors.New(t.scrub(err.Error()))
}

func (t *httpTransport) close() { t.client.CloseIdleConnections() }

// ---- Syslog ----

type syslogTransport struct {
	d    store.LogDestination
	host string
	tls  *tls.Config
	mu   sync.Mutex
	conn net.Conn
}

func newSyslogTransport(d *store.LogDestination, host string) (*syslogTransport, error) {
	t := &syslogTransport{d: *d, host: host}
	if d.Protocol == "tls" {
		h, _, err := net.SplitHostPort(d.URL)
		if err != nil {
			return nil, err
		}
		if t.tls, err = tlsConfig(d, h); err != nil {
			return nil, err
		}
	}
	return t, nil
}

func (t *syslogTransport) dial(ctx context.Context) (net.Conn, error) {
	d := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	switch t.d.Protocol {
	case "udp":
		return d.DialContext(ctx, "udp", t.d.URL)
	case "tls":
		td := tls.Dialer{NetDialer: &d, Config: t.tls}
		return td.DialContext(ctx, "tcp", t.d.URL)
	default:
		return d.DialContext(ctx, "tcp", t.d.URL)
	}
}

// UDP datagrams stay small enough for any receiver and network path.
const (
	maxUDP = 8 << 10
	maxTCP = 64 << 10
)

func (t *syslogTransport) send(ctx context.Context, batch []Entry) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.conn == nil {
		c, err := t.dial(ctx)
		if err != nil {
			return err
		}
		t.conn = c
	}
	deadline := time.Now().Add(15 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	t.conn.SetWriteDeadline(deadline)
	fail := func(err error) error {
		t.conn.Close()
		t.conn = nil
		return err
	}
	if t.d.Protocol == "udp" {
		for i := range batch {
			if _, err := t.conn.Write(syslogMessage(&batch[i], t.host, t.d.Facility, maxUDP)); err != nil {
				return fail(err)
			}
		}
		return nil
	}
	var buf bytes.Buffer
	for i := range batch {
		m := syslogMessage(&batch[i], t.host, t.d.Facility, maxTCP)
		if t.d.Framing == "newline" {
			buf.Write(m)
			buf.WriteByte('\n')
		} else { // octet counting, RFC 6587
			fmt.Fprintf(&buf, "%d ", len(m))
			buf.Write(m)
		}
	}
	if _, err := t.conn.Write(buf.Bytes()); err != nil {
		return fail(err)
	}
	return nil
}

func (t *syslogTransport) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.conn != nil {
		t.conn.Close()
		t.conn = nil
	}
}

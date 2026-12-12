// Package logship sends service logs to outside tools for longer history:
// Grafana Loki, syslog servers (UDP, TCP or TLS), OpenTelemetry collectors
// (OTLP over HTTP) and any HTTP endpoint that accepts JSON.
//
// The panel itself forwards the logs: it follows the Docker log stream of
// each container that a destination wants and batches the lines out. No
// extra agent runs, Docker keeps its default log driver (so the panel's own
// log views keep working), and nothing runs at all until a destination is
// turned on.
package logship

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Entry is one log line.
type Entry struct {
	Time      time.Time
	Line      string
	Stream    string // "stdout" | "stderr"
	Source    string // "app" (container output) | "build" | "cron"
	Project   string
	Service   string
	AppID     int64
	ParentID  int64  // previews: the app they preview
	Container string // short container id
	Job       string // cron job name
}

// maxLine caps one line; longer lines are cut.
const maxLine = 32 << 10

func clipLine(s string) string {
	s = strings.TrimRight(s, "\r\n")
	if len(s) <= maxLine {
		return s
	}
	s = s[:maxLine]
	for !utf8.ValidString(s) && len(s) > 0 {
		s = s[:len(s)-1]
	}
	return s + " …[cut]"
}

func (e *Entry) size() int { return len(e.Line) + 96 }

// severity maps the stream to a level: stderr counts as an error.
func (e *Entry) isErr() bool { return e.Stream == "stderr" }

// parseLabels reads "key=value" pairs, one per line or comma-separated.
func parseLabels(s string) [][2]string {
	var out [][2]string
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == ',' }) {
		k, v, ok := strings.Cut(part, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if ok && k != "" {
			out = append(out, [2]string{k, v})
		}
	}
	return out
}

// ---- Grafana Loki (push API, JSON) ----

func lokiLabels(e *Entry, host string, extra [][2]string) map[string]string {
	l := map[string]string{"job": "simplepanel", "project": e.Project, "service": e.Service, "source": e.Source, "stream": e.Stream}
	if host != "" {
		l["host"] = host
	}
	for _, kv := range extra {
		l[kv[0]] = kv[1]
	}
	return l
}

func encodeLoki(batch []Entry, host string, extra [][2]string) ([]byte, error) {
	type stream struct {
		Stream map[string]string `json:"stream"`
		Values [][2]string       `json:"values"`
	}
	byKey := map[string]*stream{}
	var order []string
	for i := range batch {
		e := &batch[i]
		labels := lokiLabels(e, host, extra)
		key := labelKey(labels)
		st := byKey[key]
		if st == nil {
			st = &stream{Stream: labels}
			byKey[key] = st
			order = append(order, key)
		}
		line := e.Line
		if e.Job != "" {
			line = "[" + e.Job + "] " + line
		}
		st.Values = append(st.Values, [2]string{strconv.FormatInt(e.Time.UnixNano(), 10), line})
	}
	out := struct {
		Streams []*stream `json:"streams"`
	}{}
	for _, k := range order {
		out.Streams = append(out.Streams, byKey[k])
	}
	return json.Marshal(out)
}

func labelKey(l map[string]string) string {
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(0)
		b.WriteString(l[k])
		b.WriteByte(0)
	}
	return b.String()
}

// ---- OpenTelemetry (OTLP/HTTP, JSON encoding) ----

type otlpValue struct {
	StringValue string `json:"stringValue"`
}
type otlpKV struct {
	Key   string    `json:"key"`
	Value otlpValue `json:"value"`
}

func kv(k, v string) otlpKV { return otlpKV{k, otlpValue{v}} }

func encodeOTLP(batch []Entry, host string, extra [][2]string) ([]byte, error) {
	type record struct {
		TimeUnixNano         string    `json:"timeUnixNano"`
		ObservedTimeUnixNano string    `json:"observedTimeUnixNano"`
		SeverityNumber       int       `json:"severityNumber"`
		SeverityText         string    `json:"severityText"`
		Body                 otlpValue `json:"body"`
		Attributes           []otlpKV  `json:"attributes"`
	}
	type scopeLogs struct {
		Scope      map[string]string `json:"scope"`
		LogRecords []record          `json:"logRecords"`
	}
	type resourceLogs struct {
		Resource  map[string][]otlpKV `json:"resource"`
		ScopeLogs []scopeLogs         `json:"scopeLogs"`
	}
	byRes := map[string]*resourceLogs{}
	var order []string
	observed := strconv.FormatInt(time.Now().UnixNano(), 10)
	for i := range batch {
		e := &batch[i]
		key := e.Project + "\x00" + e.Service
		rl := byRes[key]
		if rl == nil {
			attrs := []otlpKV{kv("service.name", e.Service), kv("service.namespace", e.Project)}
			if host != "" {
				attrs = append(attrs, kv("host.name", host))
			}
			for _, x := range extra {
				attrs = append(attrs, kv(x[0], x[1]))
			}
			rl = &resourceLogs{Resource: map[string][]otlpKV{"attributes": attrs},
				ScopeLogs: []scopeLogs{{Scope: map[string]string{"name": "simplepanel"}}}}
			byRes[key] = rl
			order = append(order, key)
		}
		r := record{TimeUnixNano: strconv.FormatInt(e.Time.UnixNano(), 10), ObservedTimeUnixNano: observed,
			SeverityNumber: 9, SeverityText: "INFO", Body: otlpValue{e.Line},
			Attributes: []otlpKV{kv("log.iostream", e.Stream), kv("simplepanel.source", e.Source)}}
		if e.isErr() {
			r.SeverityNumber, r.SeverityText = 17, "ERROR"
		}
		if e.Container != "" {
			r.Attributes = append(r.Attributes, kv("container.id", e.Container))
		}
		if e.Job != "" {
			r.Attributes = append(r.Attributes, kv("simplepanel.cron_job", e.Job))
		}
		rl.ScopeLogs[0].LogRecords = append(rl.ScopeLogs[0].LogRecords, r)
	}
	out := struct {
		ResourceLogs []*resourceLogs `json:"resourceLogs"`
	}{}
	for _, k := range order {
		out.ResourceLogs = append(out.ResourceLogs, byRes[k])
	}
	return json.Marshal(out)
}

// ---- Generic HTTP (JSON array) ----

func encodeJSON(batch []Entry, host string, extra [][2]string) ([]byte, error) {
	out := make([]map[string]string, len(batch))
	for i := range batch {
		e := &batch[i]
		m := map[string]string{
			"time": e.Time.UTC().Format(time.RFC3339Nano), "message": e.Line, "level": "info", "stream": e.Stream,
			"source": e.Source, "project": e.Project, "service": e.Service,
		}
		if e.isErr() {
			m["level"] = "error"
		}
		if host != "" {
			m["host"] = host
		}
		if e.Container != "" {
			m["container"] = e.Container
		}
		if e.Job != "" {
			m["job"] = e.Job
		}
		for _, x := range extra {
			if _, taken := m[x[0]]; !taken {
				m[x[0]] = x[1]
			}
		}
		out[i] = m
	}
	return json.Marshal(out)
}

// ---- Syslog (RFC 5424) ----

// syslogName keeps printable ASCII without spaces, as RFC 5424 header
// fields require.
func syslogName(s string, max int) string {
	var b strings.Builder
	for _, r := range s {
		if r > 32 && r < 127 {
			b.WriteRune(r)
		}
		if b.Len() >= max {
			break
		}
	}
	if b.Len() == 0 {
		return "-"
	}
	return b.String()
}

// syslogMessage formats one entry as an RFC 5424 message (no framing).
// The app name is project_service, the process id the container, and the
// message id the source (app, build or cron).
func syslogMessage(e *Entry, host string, facility int, max int) []byte {
	sev := 6 // informational
	if e.isErr() {
		sev = 3 // error
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "<%d>1 %s %s %s %s %s - ", facility*8+sev, e.Time.UTC().Format("2006-01-02T15:04:05.000000Z"),
		syslogName(host, 255), syslogName(e.Project+"_"+e.Service, 48), syslogName(e.Container, 128), syslogName(e.Source, 32))
	line := e.Line
	if e.Job != "" {
		line = "[" + e.Job + "] " + line
	}
	if room := max - b.Len(); len(line) > room && room > 0 {
		line = line[:room]
		for !utf8.ValidString(line) && len(line) > 0 {
			line = line[:len(line)-1]
		}
	}
	b.WriteString(line)
	return b.Bytes()
}

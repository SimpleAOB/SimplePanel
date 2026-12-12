// Package logq pages and searches log text. It is shared by the logs
// panel, the HTTP API, the CLI and the MCP tools, so they all page and
// filter logs the same way.
//
// Pages run newest first: the first page is the end of the log, and each
// page's Older cursor asks for the lines just before it. Polling for new
// lines uses the Newest cursor instead.
//
// Container logs start every line with an RFC 3339 timestamp, so their
// cursors are a timestamp plus a count of lines that share it (several
// lines can have the same time). Build logs and cron output have no
// timestamps and never change once written, so their cursors are line
// numbers.
package logq

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Cursor marks a position between two lines.
type Cursor struct {
	TS   time.Time // timestamped logs: the line's time
	N    int       // timestamped: lines with time TS on the far side; static: line index
	Line bool      // a line-number cursor
}

// IsZero reports whether the cursor is unset.
func (c Cursor) IsZero() bool { return !c.Line && c.TS.IsZero() }

// String encodes the cursor as an opaque token.
func (c Cursor) String() string {
	switch {
	case c.Line:
		return "L" + strconv.Itoa(c.N)
	case c.TS.IsZero():
		return ""
	default:
		return "T" + strconv.FormatInt(c.TS.UnixNano(), 10) + "." + strconv.Itoa(c.N)
	}
}

// ErrCursor is returned for a cursor token that can't be read.
var ErrCursor = errors.New("bad cursor: pass a cursor exactly as a previous call returned it")

// ParseCursor reads a token made by Cursor.String. An empty token is the
// zero cursor.
func ParseCursor(s string) (Cursor, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Cursor{}, nil
	}
	switch s[0] {
	case 'L':
		n, err := strconv.Atoi(s[1:])
		if err != nil || n < 0 {
			return Cursor{}, ErrCursor
		}
		return Cursor{Line: true, N: n}, nil
	case 'T':
		ns, k, ok := strings.Cut(s[1:], ".")
		a, err1 := strconv.ParseInt(ns, 10, 64)
		b, err2 := strconv.Atoi(k)
		if !ok || err1 != nil || err2 != nil || a <= 0 || b < 0 {
			return Cursor{}, ErrCursor
		}
		return Cursor{TS: time.Unix(0, a).UTC(), N: b}, nil
	}
	return Cursor{}, ErrCursor
}

// Query says which lines to return.
type Query struct {
	Limit    int       // most lines to return; 0 means DefaultLimit
	MaxBytes int       // most bytes to return; 0 means no cap
	Before   Cursor    // only lines before this (an Older cursor)
	After    Cursor    // only lines after this (a Newest cursor)
	Since    time.Time // only lines at or after this time
	Until    time.Time // only lines before this time
	Search   Matcher
	Level    string // "", "all", "error", "warn" (warnings and errors) or "no-debug"
}

// DefaultLimit is the page size when a query gives none.
const DefaultLimit = 200

// Filtering reports whether the query drops lines by content or time, so
// a source may need to read further back to fill a page.
func (q Query) Filtering() bool {
	return q.Search != nil || (q.Level != "" && q.Level != "all") || !q.Before.IsZero() || !q.Until.IsZero()
}

// Page is one page of matching lines, oldest first.
type Page struct {
	Lines    []string `json:"-"`
	Text     string   `json:"logs"`
	Count    int      `json:"count"`
	Older    string   `json:"older,omitempty"`  // cursor for the page before; empty when there's none
	Newest   string   `json:"newest,omitempty"` // cursor to poll for lines after this page
	Scanned  int      `json:"scanned"`          // lines looked at
	Partial  bool     `json:"partial,omitempty"`
	BytesCut bool     `json:"bytesCut,omitempty"` // the byte cap ended the page early
}

// ValidLevel reports whether s is a level Filter understands.
func ValidLevel(s string) bool {
	switch s {
	case "", "all", "error", "warn", "no-debug":
		return true
	}
	return false
}

// Matcher tells whether a line's text matches a search.
type Matcher interface{ MatchString(string) bool }

// literal is a plain-text search. Case-insensitive search lower-cases the
// line, which is several times faster than a (?i) regular expression.
type literal struct {
	s    string
	fold bool
}

func (l literal) MatchString(text string) bool {
	if l.fold {
		return strings.Contains(strings.ToLower(text), l.s)
	}
	return strings.Contains(text, l.s)
}

// Compile builds a search matcher. Plain text matches literally; regex
// uses Go's RE2 syntax. Matching ignores case unless caseSensitive.
// An empty search returns nil.
func Compile(search string, regex, caseSensitive bool) (Matcher, error) {
	if search == "" {
		return nil, nil
	}
	if len(search) > 1000 {
		return nil, errors.New("search is too long")
	}
	if !regex {
		if !caseSensitive {
			return literal{strings.ToLower(search), true}, nil
		}
		return literal{search, false}, nil
	}
	p := search
	if !caseSensitive {
		p = "(?i)" + p
	}
	re, err := regexp.Compile(p)
	if err != nil {
		return nil, fmt.Errorf("search: %v", strings.TrimPrefix(err.Error(), "error parsing regexp: "))
	}
	return re, nil
}

type line struct {
	text string // without the trailing newline
	ts   time.Time
	head bool // starts with its own timestamp
}

// parse splits text into lines. A line without a timestamp takes the
// time of the line before it, so stack traces stay with their first line.
func parse(text string) ([]line, bool) {
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil, false
	}
	raw := strings.Split(text, "\n")
	out := make([]line, len(raw))
	stamped := false
	var last time.Time
	for i, l := range raw {
		out[i].text = l
		if ts, ok := Timestamp(l); ok {
			out[i].ts, out[i].head, last, stamped = ts, true, ts, true
		} else {
			out[i].ts = last
		}
	}
	return out, stamped
}

// Timestamp reads the RFC 3339 time a Docker log line starts with.
func Timestamp(l string) (time.Time, bool) {
	if len(l) < 20 || l[4] != '-' || l[10] != 'T' {
		return time.Time{}, false
	}
	v, _, _ := strings.Cut(l, " ")
	ts, err := time.Parse(time.RFC3339Nano, v)
	return ts, err == nil
}

// Filter returns the newest page of lines in text that match q. more says
// that the source has lines older than text (it was read with a tail), so
// Older stays set even when text ran out.
func Filter(text string, q Query, more bool) Page {
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	lines, stamped := parse(text)
	useTS := stamped && !q.Before.Line && !q.After.Line

	// For a timestamp cursor, lines sharing one time are told apart by
	// how many of them sit after (Before) or before (After) the cursor.
	sameAfter := make([]int, len(lines))  // lines with this time at or after i
	sameBefore := make([]int, len(lines)) // lines with this time at or before i
	if useTS {
		for i := range lines {
			if i > 0 && lines[i].ts.Equal(lines[i-1].ts) {
				sameBefore[i] = sameBefore[i-1] + 1
			} else {
				sameBefore[i] = 1
			}
		}
		for i := len(lines) - 1; i >= 0; i-- {
			if i < len(lines)-1 && lines[i].ts.Equal(lines[i+1].ts) {
				sameAfter[i] = sameAfter[i+1] + 1
			} else {
				sameAfter[i] = 1
			}
		}
	}

	inRange := func(i int) bool {
		l := lines[i]
		if c := q.Before; !c.IsZero() {
			if c.Line || !useTS {
				if !c.Line || i >= c.N {
					return false
				}
			} else if l.ts.After(c.TS) || (l.ts.Equal(c.TS) && sameAfter[i] <= c.N) {
				return false
			}
		}
		if c := q.After; !c.IsZero() {
			if c.Line || !useTS {
				if !c.Line || i <= c.N {
					return false
				}
			} else if l.ts.Before(c.TS) || (l.ts.Equal(c.TS) && sameBefore[i] <= c.N) {
				return false
			}
		}
		if !q.Since.IsZero() && (l.ts.IsZero() || l.ts.Before(q.Since)) {
			return false
		}
		if !q.Until.IsZero() && (l.ts.IsZero() || !l.ts.Before(q.Until)) {
			return false
		}
		return true
	}

	keep := levelFilter(q.Level)
	var match []int
	for i := range lines {
		if !inRange(i) {
			continue
		}
		body := lines[i].text
		if lines[i].head {
			if _, rest, ok := strings.Cut(body, " "); ok {
				body = rest
			}
		}
		if keep != nil && !keep(body, lines, i) {
			continue
		}
		if q.Search != nil && !q.Search.MatchString(body) {
			continue
		}
		match = append(match, i)
	}

	// Take the newest lines that fit.
	start, size := len(match), 0
	bytesCut := false
	for start > 0 && len(match)-start < limit {
		n := len(lines[match[start-1]].text) + 1
		if q.MaxBytes > 0 && size+n > q.MaxBytes && start < len(match) {
			bytesCut = true
			break
		}
		size += n
		start--
	}
	page := Page{Scanned: len(lines), BytesCut: bytesCut}
	picked := match[start:]
	page.Lines = make([]string, len(picked))
	for j, i := range picked {
		page.Lines[j] = lines[i].text
	}
	page.Count = len(picked)
	if len(picked) > 0 {
		page.Text = strings.Join(page.Lines, "\n") + "\n"
	}

	cursorAt := func(i int, before bool) Cursor {
		if !useTS {
			return Cursor{Line: true, N: i}
		}
		if before {
			return Cursor{TS: lines[i].ts, N: sameAfter[i]}
		}
		return Cursor{TS: lines[i].ts, N: sameBefore[i]}
	}
	switch {
	case len(picked) > 0:
		if start > 0 || more {
			page.Older = cursorAt(picked[0], true).String()
		}
		page.Newest = cursorAt(picked[len(picked)-1], false).String()
	case more && !q.Before.IsZero():
		page.Older = q.Before.String()
	case more && len(lines) > 0:
		page.Older = cursorAt(0, true).String()
	}
	if len(picked) == 0 {
		// Nothing new: keep polling from the same place, or from the end
		// of what was read when nothing matched at all.
		switch {
		case !q.After.IsZero():
			page.Newest = q.After.String()
		case len(lines) > 0 && q.Before.IsZero():
			page.Newest = cursorAt(len(lines)-1, false).String()
		}
	}
	return page
}

// ---- Log levels ----

// Kept strict (whole words, common formats) so ordinary text like
// "0 errors" isn't flagged. Matches web/src/lib/logs.js.
var (
	reError = regexp.MustCompile(`(?i:\[(?:error|err|fatal|crit(?:ical)?|panic|emerg)\])|\b(?:ERROR|ERR|FATAL|CRIT(?:ICAL)?|PANIC|EMERG(?:ENCY)?|ALERT|SEVERE)\b|\blevel[=:]"?(?:error|fatal|crit|panic)|"level":\s*"(?:error|fatal|critical|panic)"|\b[Ee]rror:|^Traceback \(most recent call last\)|\bUnhandled(?:Promise)?Rejection|\b[A-Z]\w*(?:Error|Exception)[:\s]`)
	reWarn  = regexp.MustCompile(`(?i:\[warn(?:ing)?\])|\b(?:WARN(?:ING)?)\b|\blevel[=:]"?warn|"level":\s*"warn(?:ing)?"|\b[Ww]arning:`)
	reDebug = regexp.MustCompile(`(?i:\[(?:debug|trace)\])|\b(?:DEBUG|TRACE)\b|\blevel[=:]"?(?:debug|trace)|"level":\s*"(?:debug|trace)"`)
)

// Words one of which every match of the patterns above contains, in lower
// case. Go's regexp is slow on these patterns (about 25 µs a line), so a
// line is only matched against one after a cheap check for its words.
var (
	keysError = []string{"err", "fatal", "crit", "panic", "emerg", "alert", "severe", "traceback", "unhandled", "exception"}
	keysWarn  = []string{"warn"}
	keysDebug = []string{"debug", "trace"}
)

func hasAny(lower string, keys []string) bool {
	for _, k := range keys {
		if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

// LevelOf returns "error", "warn", "debug" or "" for a line's text.
func LevelOf(text string) string {
	lower := strings.ToLower(text)
	switch {
	case hasAny(lower, keysError) && reError.MatchString(text):
		return "error"
	case hasAny(lower, keysWarn) && reWarn.MatchString(text):
		return "warn"
	case hasAny(lower, keysDebug) && reDebug.MatchString(text):
		return "debug"
	}
	return ""
}

func levelFilter(level string) func(body string, lines []line, i int) bool {
	of := func(body string, lines []line, i int) string {
		lv := LevelOf(body)
		// Indented lines right after an error (stack traces) count as part of it.
		if lv == "" && i > 0 && len(body) > 1 && (body[0] == ' ' || body[0] == '\t') && strings.TrimSpace(body) != "" {
			prev := lines[i-1].text
			if lines[i-1].head {
				_, prev, _ = strings.Cut(prev, " ")
			}
			if LevelOf(prev) == "error" {
				return "error"
			}
		}
		return lv
	}
	switch level {
	case "error":
		return func(b string, ls []line, i int) bool { return of(b, ls, i) == "error" }
	case "warn":
		return func(b string, ls []line, i int) bool { lv := of(b, ls, i); return lv == "error" || lv == "warn" }
	case "no-debug":
		return func(b string, ls []line, i int) bool { return of(b, ls, i) != "debug" }
	}
	return nil
}

// ---- Reading from a source ----

// Fetch reads the last tail lines of a log (every line it has when tail is
// 0) at or after since (Unix seconds, 0 for all).
type Fetch func(ctx context.Context, tail int, since int64) (string, error)

// ScanLines is the most lines Read looks through for one page. Docker
// logs are capped at 30 MB a container; this keeps a search's memory use
// small on a 1 GB server while still covering a typical day of output.
const ScanLines = 20000

// Read returns a page from a log that can only be read from its end, such
// as a running container's. When the query filters lines it reads further
// back, up to ScanLines, until the page fills. Page.Partial says that older
// lines exist that weren't searched.
func Read(ctx context.Context, fetch Fetch, q Query) (Page, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	var since int64
	if !q.Since.IsZero() {
		since = q.Since.Unix()
	}
	if !q.After.IsZero() && !q.After.Line {
		// Polling: everything since the cursor's second, filtered exactly below.
		if s := q.After.TS.Unix(); s > since {
			since = s
		}
		// Docker reads a tail backwards from the end, so a small one is
		// cheap; asking for ScanLines here made every 2 s poll read 20,000
		// lines. More new lines than this between polls means a busy app,
		// and the page shows the newest of them.
		text, err := fetch(ctx, max(2*limit, 1000), since)
		if err != nil && text == "" {
			return Page{}, err
		}
		return Filter(text, q, false), nil
	}
	tail := limit + 1
	if q.Filtering() {
		tail = max(4*limit, 1000)
	}
	for {
		tail = min(tail, ScanLines)
		text, err := fetch(ctx, tail, since)
		if err != nil && text == "" {
			return Page{}, err
		}
		n := strings.Count(text, "\n")
		more := n >= tail
		p := Filter(text, q, more)
		if p.Count >= limit || !more || p.BytesCut {
			return p, nil
		}
		if tail >= ScanLines {
			// Docker can only be read from the end, so nothing older than
			// this window can be reached: stop paging once it runs out.
			p.Partial = true
			if p.Count == 0 {
				p.Older = ""
			}
			return p, nil
		}
		// Straight to the most that's searched: each read starts again
		// from the end, so growing in small steps reads lines twice.
		tail = ScanLines
	}
}

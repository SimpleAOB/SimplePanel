package logq

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func stamped(n int) string {
	var b strings.Builder
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "%s line %d\n", base.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano), i)
	}
	return b.String()
}

func plain(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "step %d\n", i)
	}
	return b.String()
}

func mustCursor(t *testing.T, s string) Cursor {
	t.Helper()
	c, err := ParseCursor(s)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Walking Older cursors visits every line exactly once, newest page first.
func TestPagesCoverEverything(t *testing.T) {
	for name, text := range map[string]string{"stamped": stamped(95), "plain": plain(95)} {
		t.Run(name, func(t *testing.T) {
			var got []string
			q := Query{Limit: 10}
			pages := 0
			for {
				p := Filter(text, q, false)
				got = append(p.Lines, got...)
				pages++
				if p.Older == "" {
					break
				}
				q.Before = mustCursor(t, p.Older)
				if pages > 20 {
					t.Fatal("too many pages")
				}
			}
			if pages != 10 || strings.Join(got, "\n")+"\n" != text {
				t.Fatalf("pages=%d, got %d lines", pages, len(got))
			}
		})
	}
}

// Lines that share a timestamp aren't lost or repeated across a page break.
func TestSameTimestampAcrossPages(t *testing.T) {
	ts := "2026-12-01T10:00:00.000000001Z"
	var b strings.Builder
	b.WriteString("2026-12-01T09:00:00Z first\n")
	for i := 0; i < 5; i++ {
		fmt.Fprintf(&b, "%s same %d\n", ts, i)
	}
	text := b.String()
	p := Filter(text, Query{Limit: 3}, false)
	if p.Count != 3 || !strings.HasSuffix(p.Lines[0], "same 2") {
		t.Fatalf("page 1: %q", p.Lines)
	}
	p2 := Filter(text, Query{Limit: 3, Before: mustCursor(t, p.Older)}, false)
	want := []string{"2026-12-01T09:00:00Z first", ts + " same 0", ts + " same 1"}
	if strings.Join(p2.Lines, "|") != strings.Join(want, "|") || p2.Older != "" {
		t.Fatalf("page 2: %q older=%q", p2.Lines, p2.Older)
	}
}

func TestPollingWithNewest(t *testing.T) {
	text := stamped(10)
	p := Filter(text, Query{Limit: 5}, false)
	if p.Newest == "" {
		t.Fatal("no newest cursor")
	}
	q := Query{After: mustCursor(t, p.Newest)}
	if n := Filter(text, q, false); n.Count != 0 || n.Newest != p.Newest {
		t.Fatalf("no new lines: count=%d newest=%q", n.Count, n.Newest)
	}
	n := Filter(stamped(13), q, false)
	if n.Count != 3 || !strings.HasSuffix(n.Lines[0], "line 10") {
		t.Fatalf("new lines: %q", n.Lines)
	}
	// Build logs grow by appending too.
	p = Filter(plain(4), Query{}, false)
	n = Filter(plain(6), Query{After: mustCursor(t, p.Newest)}, false)
	if n.Count != 2 || n.Lines[0] != "step 4" {
		t.Fatalf("plain new lines: %q", n.Lines)
	}
}

func TestSearchAndLevel(t *testing.T) {
	text := "2026-12-01T10:00:00Z GET / 200\n" +
		"2026-12-01T10:00:01Z ERROR db timeout\n" +
		"2026-12-01T10:00:01Z     at query (db.js:1)\n" +
		"2026-12-01T10:00:02Z WARN slow request\n" +
		"2026-12-01T10:00:03Z GET /health 200\n" +
		"2026-12-01T10:00:04Z [debug] tick\n"
	re, _ := Compile("get", false, false)
	if p := Filter(text, Query{Search: re}, false); p.Count != 2 {
		t.Fatalf("search: %q", p.Lines)
	}
	// The timestamp itself isn't searched.
	re, _ = Compile("2026", false, false)
	if p := Filter(text, Query{Search: re}, false); p.Count != 0 {
		t.Fatalf("timestamp matched: %q", p.Lines)
	}
	re, _ = Compile(`/health\s+\d+`, true, false)
	if p := Filter(text, Query{Search: re}, false); p.Count != 1 {
		t.Fatalf("regex: %q", p.Lines)
	}
	re, _ = Compile("error", false, true)
	if p := Filter(text, Query{Search: re}, false); p.Count != 0 {
		t.Fatalf("case-sensitive: %q", p.Lines)
	}
	if p := Filter(text, Query{Level: "error"}, false); p.Count != 2 {
		t.Fatalf("errors (with trace): %q", p.Lines)
	}
	if p := Filter(text, Query{Level: "warn"}, false); p.Count != 3 {
		t.Fatalf("warnings: %q", p.Lines)
	}
	if p := Filter(text, Query{Level: "no-debug"}, false); p.Count != 5 {
		t.Fatalf("no-debug: %q", p.Lines)
	}
	if _, err := Compile("(", true, false); err == nil {
		t.Fatal("bad regex accepted")
	}
}

func TestTimeRange(t *testing.T) {
	text := stamped(10)
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	p := Filter(text, Query{Since: base.Add(3 * time.Second), Until: base.Add(6 * time.Second)}, false)
	if p.Count != 3 || !strings.HasSuffix(p.Lines[0], "line 3") {
		t.Fatalf("range: %q", p.Lines)
	}
}

func TestMaxBytes(t *testing.T) {
	p := Filter(plain(100), Query{Limit: 50, MaxBytes: 40}, false)
	if !p.BytesCut || p.Count == 0 || p.Count >= 50 || p.Older == "" {
		t.Fatalf("count=%d cut=%v older=%q", p.Count, p.BytesCut, p.Older)
	}
	// One line longer than the cap is still returned.
	p = Filter(strings.Repeat("x", 100)+"\n", Query{MaxBytes: 10}, false)
	if p.Count != 1 {
		t.Fatalf("long line dropped")
	}
}

func TestMoreKeepsOlder(t *testing.T) {
	p := Filter(stamped(5), Query{Limit: 10}, true)
	if p.Older == "" {
		t.Fatal("older lost when the source has more")
	}
}

func TestCursorRoundTrip(t *testing.T) {
	for _, c := range []Cursor{{Line: true, N: 7}, {TS: time.Unix(1700000000, 123).UTC(), N: 2}} {
		if got := mustCursor(t, c.String()); got != c {
			t.Fatalf("%v != %v", got, c)
		}
	}
	for _, bad := range []string{"x", "L-1", "T1", "Tabc.1", "T0.0"} {
		if _, err := ParseCursor(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

// Read widens its tail until a filtered page fills, and stops at ScanLines.
func TestReadWidens(t *testing.T) {
	all := stamped(50000)
	lines := strings.SplitAfter(strings.TrimSuffix(all, "\n"), "\n")
	var tails []int
	fetch := func(_ context.Context, tail int, _ int64) (string, error) {
		tails = append(tails, tail)
		if tail <= 0 || tail > len(lines) {
			tail = len(lines)
		}
		return strings.Join(lines[len(lines)-tail:], "") + "\n", nil
	}
	re, _ := Compile("line 100$", true, false)
	p, err := Read(context.Background(), fetch, Query{Limit: 5, Search: re})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Partial || p.Count != 0 || p.Scanned != ScanLines || tails[len(tails)-1] != ScanLines {
		t.Fatalf("partial=%v count=%d scanned=%d tails=%v", p.Partial, p.Count, p.Scanned, tails)
	}
	re, _ = Compile("line 4999[0-9]$", true, false)
	tails = nil
	p, _ = Read(context.Background(), fetch, Query{Limit: 5, Search: re})
	if p.Count != 5 || len(tails) != 1 || p.Older == "" {
		t.Fatalf("count=%d tails=%v older=%q", p.Count, tails, p.Older)
	}
	// An unfiltered page reads just one more line than it shows.
	tails = nil
	p, _ = Read(context.Background(), fetch, Query{Limit: 100})
	if p.Count != 100 || tails[0] != 101 || p.Older == "" {
		t.Fatalf("count=%d tails=%v", p.Count, tails)
	}
}

package logq

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func benchText(n int) string {
	var b strings.Builder
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		msg := fmt.Sprintf("INFO GET /api/products/%d?page=%d 200 %dms user=%d ua=Mozilla/5.0 (X11; Linux x86_64)", i, i%17, i%90, i%5000)
		if i%457 == 13 {
			msg = fmt.Sprintf("ERROR payment gateway timeout after 30000ms (order #%d)", i)
		}
		fmt.Fprintf(&b, "%s %s\n", base.Add(time.Duration(i)*time.Millisecond).Format(time.RFC3339Nano), msg)
	}
	return b.String()
}

func BenchmarkFilter(b *testing.B) {
	text := benchText(ScanLines)
	re, _ := Compile("zzznomatch", false, false)
	for name, q := range map[string]Query{
		"page":   {Limit: 300},
		"search": {Limit: 300, Search: re},
		"level":  {Limit: 300, Level: "error"},
	} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				Filter(text, q, false)
			}
		})
	}
}

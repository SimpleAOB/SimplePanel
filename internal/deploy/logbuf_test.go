package deploy

import (
	"fmt"
	"strings"
	"testing"
)

// A long build log keeps its start and its end, where the error is.
func TestLogBufKeepsStartAndEnd(t *testing.T) {
	lb := &logBuf{}
	lb.addSecret("hunter2-secret")
	for i := 0; i < 40000; i++ {
		fmt.Fprintf(lb, "step %05d token=hunter2-secret\n", i)
	}
	lb.Printf("build failed: exit 1")
	s := lb.String()
	if len(s) > maxLog+200 {
		t.Fatalf("log is %d bytes", len(s))
	}
	if !strings.HasPrefix(s, "step 00000 ") || !strings.HasSuffix(s, "==> build failed: exit 1\n") {
		t.Fatalf("start or end lost: %q ... %q", s[:40], s[len(s)-40:])
	}
	if !strings.Contains(s, "KB of output cut from the middle") || strings.Contains(s, "hunter2") {
		t.Fatal("missing cut marker or secret not masked")
	}
	for _, l := range strings.Split(strings.TrimSuffix(s, "\n"), "\n") {
		if !strings.HasPrefix(l, "step ") && !strings.HasPrefix(l, "[... ") && !strings.HasPrefix(l, "==> ") {
			t.Fatalf("partial line kept: %q", l)
		}
	}
	// Short logs are untouched.
	lb = &logBuf{}
	fmt.Fprint(lb, "hello\n")
	if lb.String() != "hello\n" {
		t.Fatalf("short log: %q", lb.String())
	}
}

package twofactor

import (
	"encoding/base32"
	"strings"
	"testing"
	"time"
)

// Test vectors from RFC 6238, appendix B (SHA-1), last 6 of the 8 digits.
func TestRFC6238(t *testing.T) {
	secret := base32.StdEncoding.EncodeToString([]byte("12345678901234567890"))
	for unix, want := range map[int64]string{
		59: "287082", 1111111109: "081804", 1111111111: "050471",
		1234567890: "005924", 2000000000: "279037", 20000000000: "353130",
	} {
		if got, err := Code(secret, Step(time.Unix(unix, 0))); err != nil || got != want {
			t.Errorf("t=%d: got %s (%v), want %s", unix, got, err, want)
		}
	}
}

func TestMatchWindow(t *testing.T) {
	s, at := NewSecret(), time.Unix(1_800_000_000, 0)
	for d := int64(-3); d <= 3; d++ {
		c, _ := Code(s, Step(at)+d)
		step, ok := Match(s, c, at)
		if want := d >= -1 && d <= 1; ok != want || (ok && step != Step(at)+d) {
			t.Errorf("drift %d: ok=%v step=%d", d, ok, step)
		}
	}
	if _, ok := Match("", "000000", at); ok {
		t.Error("an empty secret must never match")
	}
}

func TestBackupCodesAndQR(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range NewBackupCodes() {
		if len(c) != 11 || c[5] != '-' || seen[c] || IsAppCode(Clean(c)) {
			t.Errorf("bad code %q", c)
		}
		seen[c] = true
	}
	if len(seen) != BackupCodes {
		t.Errorf("%d codes", len(seen))
	}
	if Clean(" 123 456 ") != "123456" || !IsAppCode("123456") || Clean("K7WQM-3xh9p") != "k7wqm3xh9p" {
		t.Error("Clean")
	}
	u := URI(NewSecret(), "boss@panel.example.com")
	if !strings.HasPrefix(u, "otpauth://totp/SimplePanel:boss@panel.example.com?") {
		t.Error(u)
	}
	if q, err := NewQR(u); err != nil || q.Size < 21 || !strings.HasPrefix(q.Path, "M0 0h7v1h-7z") {
		t.Errorf("qr: %v", err)
	}
}

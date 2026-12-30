// Package twofactor implements authenticator-app codes (TOTP, RFC 6238)
// and one-time backup codes.
package twofactor

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"

	"rsc.io/qr"
)

const (
	issuer = "SimplePanel"
	period = 30 // seconds a code is shown for
	// drift is how many steps early or late a code may be, for phones and
	// servers whose clocks are a little off.
	drift = 1
	// BackupCodes is how many backup codes a user gets.
	BackupCodes = 10
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewSecret returns a random 160-bit secret in base32, the form
// authenticator apps take.
func NewSecret() string {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b32.EncodeToString(b)
}

// Code is the 6-digit code for a time step.
func Code(secret string, step int64) (string, error) {
	key, err := b32.DecodeString(secret)
	if err != nil || len(key) == 0 {
		return "", fmt.Errorf("bad two-factor secret")
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	// SHA-1 is what authenticator apps support everywhere; HMAC doesn't
	// depend on its collision resistance.
	m := hmac.New(sha1.New, key)
	m.Write(msg[:])
	sum := m.Sum(nil)
	o := sum[len(sum)-1] & 0x0f
	n := binary.BigEndian.Uint32(sum[o:o+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", n%1_000_000), nil
}

// Step is the time step t falls in.
func Step(t time.Time) int64 { return t.Unix() / period }

// Match returns the time step code belongs to, if it is valid around t.
func Match(secret, code string, t time.Time) (int64, bool) {
	var found int64
	ok := false
	for s := Step(t) - drift; s <= Step(t)+drift; s++ {
		want, err := Code(secret, s)
		if err != nil {
			return 0, false
		}
		if subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			found, ok = s, true
		}
	}
	return found, ok
}

// Clean removes the spaces and dashes people type or paste in codes.
func Clean(code string) string {
	return strings.ToLower(strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' || r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, code))
}

// IsAppCode reports whether a cleaned code looks like an authenticator
// code rather than a backup code.
func IsAppCode(code string) bool {
	if len(code) != 6 {
		return false
	}
	for _, c := range code {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// Letters and digits that can't be mistaken for each other.
const alphabet = "abcdefghjkmnpqrstuvwxyz23456789"

// NewBackupCodes returns fresh one-time codes such as "k7wqm-3xh9p".
func NewBackupCodes() []string {
	out := make([]string, BackupCodes)
	for i := range out {
		var sb strings.Builder
		for sb.Len() < 11 {
			if sb.Len() == 5 {
				sb.WriteByte('-')
			}
			var b [1]byte
			if _, err := rand.Read(b[:]); err != nil {
				panic(err)
			}
			if int(b[0]) < 256/len(alphabet)*len(alphabet) { // no modulo bias
				sb.WriteByte(alphabet[int(b[0])%len(alphabet)])
			}
		}
		out[i] = sb.String()
	}
	return out
}

// URI is the otpauth:// address an authenticator app reads from the QR
// code. account tells several panels apart in the app.
func URI(secret, account string) string {
	q := url.Values{"secret": {secret}, "issuer": {issuer}, "algorithm": {"SHA1"}, "digits": {"6"}, "period": {fmt.Sprint(period)}}
	return "otpauth://totp/" + url.PathEscape(issuer+":"+account) + "?" + q.Encode()
}

// QR is a QR code as an SVG path, one unit per module, on a Size x Size
// grid without the quiet zone.
type QR struct {
	Size int    `json:"size"`
	Path string `json:"path"`
}

// NewQR draws text as a QR code.
func NewQR(text string) (*QR, error) {
	c, err := qr.Encode(text, qr.M)
	if err != nil {
		return nil, err
	}
	var sb strings.Builder
	for y := 0; y < c.Size; y++ {
		for x := 0; x < c.Size; x++ {
			n := 0
			for x+n < c.Size && c.Black(x+n, y) {
				n++
			}
			if n > 0 {
				fmt.Fprintf(&sb, "M%d %dh%dv1h-%dz", x, y, n, n)
				x += n
			}
		}
	}
	return &QR{Size: c.Size, Path: sb.String()}, nil
}

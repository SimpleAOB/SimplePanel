package api

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/SimpleAOB/SimplePanel/internal/store"
)

// Branding tells servers apart: a display name shown in the browser tab
// and the panel, and an optional coloured strip across the top of every
// page with a short text such as "PRODUCTION".
type branding struct {
	Name   string `json:"name"`
	Color  string `json:"color"`  // "" (no strip), a preset name, or #rrggbb
	Text   string `json:"text"`   // shown in the strip
	SignIn bool   `json:"signIn"` // also show name and strip on the sign-in page
}

const (
	brandNameMax = 40
	brandTextMax = 100
)

// Preset strip colours; the UI maps each to theme tokens readable in dark
// and light mode.
var brandPresets = map[string]bool{"red": true, "orange": true, "yellow": true, "green": true, "blue": true, "purple": true, "gray": true}

var hexColor = regexp.MustCompile(`^#[0-9a-f]{6}$`)

func validBrandColor(c string) bool {
	return c == "" || brandPresets[c] || hexColor.MatchString(c)
}

// cleanBrandText trims, drops control and format characters (newlines,
// bidi overrides, zero-width tricks) and caps the length in characters.
func cleanBrandText(s string, max int) (string, bool) {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	return s, utf8.RuneCountInString(s) <= max
}

func (s *Server) loadBranding(ctx context.Context) branding {
	var b branding
	b.Name, _ = s.store.Setting(ctx, "brand_name")
	b.Color, _ = s.store.Setting(ctx, "brand_color")
	b.Text, _ = s.store.Setting(ctx, "brand_text")
	si, _ := s.store.Setting(ctx, "brand_signin")
	b.SignIn = si == "1"
	if !validBrandColor(b.Color) {
		b.Color = ""
	}
	return b
}

// publicBranding is what the sign-in page may show: nothing unless the
// admin opted in, so the server's name isn't handed to anyone who finds
// the address.
func (s *Server) publicBranding(ctx context.Context) *branding {
	b := s.loadBranding(ctx)
	if !b.SignIn {
		return nil
	}
	return &b
}

// getBranding is readable by every signed-in user: they all see the strip.
func (s *Server) getBranding(w http.ResponseWriter, r *http.Request, _ *store.User) {
	writeJSON(w, 200, s.loadBranding(r.Context()))
}

func (s *Server) putBranding(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	var body struct {
		Name   *string `json:"name"`
		Color  *string `json:"color"`
		Text   *string `json:"text"`
		SignIn *bool   `json:"signIn"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	set := map[string]string{}
	if body.Name != nil {
		n, ok := cleanBrandText(*body.Name, brandNameMax)
		if !ok {
			writeErr(w, 400, "keep the name to 40 characters or fewer")
			return
		}
		set["brand_name"] = n
	}
	if body.Color != nil {
		c := strings.ToLower(strings.TrimSpace(*body.Color))
		if !validBrandColor(c) {
			writeErr(w, 400, "pick one of the colours, or a hex colour like #c0392b")
			return
		}
		set["brand_color"] = c
	}
	if body.Text != nil {
		t, ok := cleanBrandText(*body.Text, brandTextMax)
		if !ok {
			writeErr(w, 400, "keep the strip text to 100 characters or fewer")
			return
		}
		set["brand_text"] = t
	}
	if body.SignIn != nil {
		set["brand_signin"] = map[bool]string{true: "1", false: ""}[*body.SignIn]
	}
	for k, v := range set {
		if err := s.store.SetSetting(r.Context(), k, v); err != nil {
			s.storeErr(w, err)
			return
		}
	}
	writeJSON(w, 200, s.loadBranding(r.Context()))
}

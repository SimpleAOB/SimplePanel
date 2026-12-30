package deploy

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Dockerfile checks that keep builds off the private network.
//
// RUN steps run in containers on a fenced network (see buildnet.go), but
// ADD <url> is different: the Docker daemon downloads the file itself, from
// the server's own network, so "ADD http://10.0.0.5/ /x" would reach
// whatever the server can. guardDockerfile finds every such ADD, has the
// file downloaded from inside the fence instead, and replaces the line with
// a COPY of the result. Base images can carry the same instruction as an
// ONBUILD trigger, which can't be rewritten, so those are refused.
//
// The rules below follow Docker's classic builder. Anything that can't be
// worked out for sure and may be a remote ADD is refused, never guessed.

// addDir is the folder in the build context that downloaded files go to.
const addDir = ".simplepanel-add"

// baseImage is what a build inherits from its base image.
type baseImage struct {
	Env     []string // KEY=value
	OnBuild []string // instructions run by the FROM line
}

// dockerfileGuard is how guardDockerfile reaches the outside.
type dockerfileGuard struct {
	// Base pulls an image and returns its settings.
	Base func(ref string) (baseImage, error)
	// Fetch downloads url into the build context as name.
	Fetch func(url, name string) error
	// Platform is this server's, e.g. "linux/amd64".
	Platform string
}

type dfInstr struct {
	first, last int // physical lines, inclusive
	cmd, args   string
}

var (
	dfEscapeRe  = regexp.MustCompile(`(?i)^#\s*escape\s*=\s*(\S*)\s*$`)
	dfDirective = regexp.MustCompile(`^#\s*[a-zA-Z][a-zA-Z0-9]*\s*=`)
	dfHeredocRe = regexp.MustCompile(`(^|[\s"'])\d*<<-?[^<\s]`)
	dfUnsafeAdd = regexp.MustCompile("(?i)://|[$\"'\\\\`]")
	dfFileName  = regexp.MustCompile(`^[A-Za-z0-9_+~@%=][A-Za-z0-9._+~@%=-]*$`)
	errDFSyntax = errors.New("it uses variable syntax SimplePanel can't check")
)

// splitDockerfile splits a Dockerfile into instructions the way Docker does:
// lines ending in the escape character continue, and comments and blank
// lines inside a continued instruction are dropped.
func splitDockerfile(text string) (lines []string, ins []dfInstr, esc byte, err error) {
	text = strings.TrimPrefix(text, "\ufeff")
	lines = strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	esc = '\\'
	directives := true
	cur, start := "", -1
	add := func(end int) {
		s := strings.TrimSpace(cur)
		if s != "" {
			cmd, args := s, ""
			if i := strings.IndexFunc(s, isDFSpace); i >= 0 {
				cmd, args = s[:i], strings.TrimSpace(s[i:])
			}
			ins = append(ins, dfInstr{first: start, last: end, cmd: strings.ToUpper(cmd), args: args})
		}
		cur, start = "", -1
	}
	last := 0
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if directives {
			if m := dfEscapeRe.FindStringSubmatch(t); m != nil {
				if m[1] != "\\" && m[1] != "`" {
					return nil, nil, 0, errors.New("the Dockerfile sets an unknown escape character")
				}
				esc = m[1][0]
				continue
			}
			directives = dfDirective.MatchString(t)
		}
		if strings.HasPrefix(t, "#") || (t == "" && start >= 0) {
			continue
		}
		if start < 0 {
			if t == "" {
				continue
			}
			start = i
		}
		last = i
		r := strings.TrimRight(l, " \t")
		if strings.HasSuffix(r, string(esc)) {
			cur += r[:len(r)-1]
			continue
		}
		cur += l
		add(i)
	}
	if start >= 0 {
		add(last)
	}
	return lines, ins, esc, nil
}

func isDFSpace(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\v' || r == '\f' }

// dfVars are the variables a build stage knows. A variable in bad has a
// value that couldn't be worked out.
type dfVars struct {
	env, args map[string]string
	bad       map[string]bool
}

func newDFVars() *dfVars {
	return &dfVars{env: map[string]string{}, args: map[string]string{}, bad: map[string]bool{}}
}

func (v *dfVars) clone() *dfVars {
	return &dfVars{env: maps.Clone(v.env), args: map[string]string{}, bad: maps.Clone(v.bad)}
}

func (v *dfVars) get(name string) (string, bool, error) {
	if v.bad[name] {
		return "", false, errDFSyntax
	}
	if s, ok := v.env[name]; ok {
		return s, true, nil
	}
	s, ok := v.args[name]
	return s, ok, nil
}

// expand resolves quotes, escapes and variables in one word, as Docker does.
func (v *dfVars) expand(s string, esc byte) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return "", errDFSyntax
			}
			b.WriteString(s[i+1 : i+1+j])
			i += j + 2
		case c == '"':
			i++
			closed := false
			for i < len(s) && !closed {
				switch {
				case s[i] == '"':
					closed = true
					i++
				case s[i] == esc && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '$' || s[i+1] == esc):
					b.WriteByte(s[i+1])
					i += 2
				case s[i] == '$':
					val, n, err := v.variable(s[i:], esc)
					if err != nil {
						return "", err
					}
					b.WriteString(val)
					i += n
				default:
					b.WriteByte(s[i])
					i++
				}
			}
			if !closed {
				return "", errDFSyntax
			}
		case c == esc:
			if i+1 < len(s) {
				b.WriteByte(s[i+1])
			}
			i += 2
		case c == '$':
			val, n, err := v.variable(s[i:], esc)
			if err != nil {
				return "", err
			}
			b.WriteString(val)
			i += n
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), nil
}

// variable resolves the $NAME or ${NAME...} that s starts with and returns
// how many bytes it took.
func (v *dfVars) variable(s string, esc byte) (string, int, error) {
	name := func(t string) string {
		n := 0
		for n < len(t) && (t[n] == '_' || t[n] >= 'a' && t[n] <= 'z' || t[n] >= 'A' && t[n] <= 'Z' || n > 0 && t[n] >= '0' && t[n] <= '9') {
			n++
		}
		return t[:n]
	}
	if len(s) > 1 && s[1] != '{' {
		n := name(s[1:])
		if n == "" {
			return "", 0, errDFSyntax
		}
		val, _, err := v.get(n)
		return val, 1 + len(n), err
	}
	if len(s) < 2 {
		return "", 0, errDFSyntax
	}
	n := name(s[2:])
	rest := s[2+len(n):]
	if n == "" || rest == "" {
		return "", 0, errDFSyntax
	}
	val, set, err := v.get(n)
	if err != nil {
		return "", 0, err
	}
	if rest[0] == '}' {
		return val, 3 + len(n), nil
	}
	op := rest
	if op[0] == ':' {
		op = op[1:]
		set = set && val != ""
	}
	if op == "" || (op[0] != '-' && op[0] != '+') {
		return "", 0, errDFSyntax
	}
	// A nested ${...}, quote or escape in the default is too clever to check.
	end := strings.IndexByte(op, '}')
	if end < 0 || strings.ContainsAny(op[:end], "{\"'"+string(esc)) {
		return "", 0, errDFSyntax
	}
	word, err := v.expand(op[1:end], esc)
	if err != nil {
		return "", 0, err
	}
	used := len(s) - len(op) + end + 1
	if set == (op[0] == '-') { // set and "-", or unset and "+"
		if op[0] == '+' {
			return "", used, nil
		}
		return val, used, nil
	}
	return word, used, nil
}

// quotedWords splits on spaces outside quotes, for ENV and ARG.
func quotedWords(s string, esc byte) []string {
	var out []string
	cur, in := "", false
	var q byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if q == 0 && isDFSpace(rune(c)) {
			if in {
				out = append(out, cur)
			}
			cur, in = "", false
			continue
		}
		in = true
		cur += string([]byte{c})
		switch {
		case c == esc && q != '\'' && i+1 < len(s):
			i++
			cur += string([]byte{s[i]})
		case q == 0 && (c == '"' || c == '\''):
			q = c
		case c == q:
			q = 0
		}
	}
	if in {
		out = append(out, cur)
	}
	return out
}

func (v *dfVars) setEnv(args string, esc byte) {
	words := quotedWords(args, esc)
	if len(words) == 0 {
		return
	}
	if !strings.Contains(words[0], "=") { // ENV name the rest of the line
		words = []string{words[0] + "=" + strings.TrimSpace(strings.TrimPrefix(args, words[0]))}
	}
	next := v.clone() // every value sees the variables from before this line
	for _, w := range words {
		k, val, _ := strings.Cut(w, "=")
		key, err := v.expand(k, esc)
		if err != nil {
			// An unknown name: any variable may have changed.
			for n := range next.env {
				next.bad[n] = true
			}
			for n := range v.args {
				next.bad[n] = true
			}
			continue
		}
		x, err := v.expand(val, esc)
		if err != nil {
			next.bad[key] = true
			continue
		}
		delete(next.bad, key)
		next.env[key] = x
	}
	v.env, v.bad = next.env, next.bad
}

func (v *dfVars) setArg(args string, esc byte, global *dfVars) {
	for _, w := range quotedWords(args, esc) {
		k, val, has := strings.Cut(w, "=")
		key, err := v.expand(k, esc)
		if err != nil {
			continue // Docker refuses these too
		}
		if !has {
			if global != nil {
				if global.bad[key] {
					v.bad[key] = true
				} else if g, ok := global.args[key]; ok {
					v.args[key] = g
				}
			}
			continue
		}
		x, err := v.expand(val, esc)
		if err != nil {
			v.bad[key] = true
			continue
		}
		v.args[key] = x // stays in bad if an ENV of unknown value hides it
	}
}

// addWords splits ADD's arguments into flags and paths.
func addWords(args string) (flags, paths []string, isJSON bool) {
	for strings.HasPrefix(args, "--") {
		f, rest := args, ""
		if i := strings.IndexFunc(args, isDFSpace); i >= 0 {
			f, rest = args[:i], strings.TrimSpace(args[i:])
		}
		flags, args = append(flags, f), rest
	}
	if strings.HasPrefix(args, "[") && json.Unmarshal([]byte(args), &paths) == nil {
		return flags, paths, true
	}
	return flags, strings.FieldsFunc(args, isDFSpace), false
}

func isRemote(s string) bool {
	s = strings.ToLower(s)
	return strings.HasPrefix(s, "http:") || strings.HasPrefix(s, "https:")
}

// addMayDownload reports whether an ADD's arguments could name a URL.
// Plain JSON quotes (["a", "b"]) don't count as quoting.
func addMayDownload(args string) bool {
	_, paths, _ := addWords(args)
	return dfUnsafeAdd.MatchString(strings.Join(paths, " "))
}

// guardDockerfile checks a Dockerfile and returns it with its remote ADDs
// replaced. changed is false when the original can be used as it is.
func guardDockerfile(text string, g dockerfileGuard) (out string, changed bool, err error) {
	lines, ins, esc, err := splitDockerfile(text)
	if err != nil {
		return "", false, err
	}
	// The classic builder skips a heredoc's lines without running them,
	// which could hide a variable's real value from the checks here.
	heredoc := slices.ContainsFunc(ins, func(in dfInstr) bool {
		return (in.cmd == "RUN" || in.cmd == "COPY" || in.cmd == "ADD") && dfHeredocRe.MatchString(in.args)
	})
	global := newDFVars()
	var cur *dfVars
	type stage struct {
		vars    *dfVars
		onbuild []string
	}
	stages := map[string]*stage{}
	var st *stage
	fetched := 0
	repl := map[int][]string{} // first line of an instruction -> new lines
	drop := map[int]bool{}

	for _, in := range ins {
		if cur == nil && in.cmd != "FROM" && in.cmd != "ARG" {
			continue // Docker refuses this Dockerfile
		}
		switch in.cmd {
		case "ARG":
			if cur == nil {
				global.setArg(in.args, esc, nil)
			} else {
				cur.setArg(in.args, esc, global)
			}
		case "ENV":
			cur.setEnv(in.args, esc)
		case "FROM":
			f := strings.FieldsFunc(in.args, isDFSpace)
			for len(f) > 0 && strings.HasPrefix(f[0], "--") {
				if p, ok := strings.CutPrefix(f[0], "--platform="); ok {
					plat, err := global.expand(p, esc)
					if err != nil {
						return "", false, fmt.Errorf("FROM %s: %w", in.args, err)
					}
					if plat != "" && plat != "linux" && plat != g.Platform && !strings.HasPrefix(plat, g.Platform+"/") {
						return "", false, fmt.Errorf("the Dockerfile asks for a %s image, but this server is %s", plat, g.Platform)
					}
				}
				f = f[1:]
			}
			if len(f) == 0 {
				return "", false, errors.New("a FROM line in the Dockerfile names no image")
			}
			ref, err := global.expand(f[0], esc)
			if err != nil {
				return "", false, fmt.Errorf("FROM %s: %w", f[0], err)
			}
			st = &stage{}
			if prev, ok := stages[strings.ToLower(ref)]; ok {
				cur = prev.vars.clone()
				for _, t := range prev.onbuild {
					if err := cur.trigger(t, global); err != nil {
						return "", false, err
					}
				}
			} else {
				cur = newDFVars()
				if ref != "" && !strings.EqualFold(ref, "scratch") {
					base, err := g.Base(ref)
					if err != nil {
						return "", false, err
					}
					for _, kv := range base.Env {
						k, val, _ := strings.Cut(kv, "=")
						cur.env[k] = val
					}
					for _, t := range base.OnBuild {
						if err := cur.trigger(t, global); err != nil {
							return "", false, fmt.Errorf("base image %s: %w", ref, err)
						}
					}
				}
			}
			st.vars = cur
			if len(f) >= 3 && strings.EqualFold(f[1], "as") {
				stages[strings.ToLower(f[2])] = st
			}
		case "ONBUILD":
			// Checked here too, not only when another stage uses it: the
			// finished image could be the base of a later build.
			if err := newDFVars().trigger(in.args, global); err != nil {
				return "", false, fmt.Errorf("the Dockerfile: %w", err)
			}
			st.onbuild = append(st.onbuild, in.args)
		case "ADD":
			flags, paths, isJSON := addWords(in.args)
			if heredoc && addMayDownload(in.args) {
				return "", false, errors.New("the Dockerfile uses heredocs (<<EOF), which SimplePanel's builder skips, together with an ADD that may download a file; replace the heredocs with ordinary RUN lines")
			}
			if len(paths) < 2 {
				continue // Docker refuses it
			}
			srcs, dest := paths[:len(paths)-1], paths[len(paths)-1]
			var local, remote []string
			for _, s := range srcs {
				x, err := cur.expand(s, esc)
				if err != nil {
					return "", false, fmt.Errorf("ADD %s: %w; use RUN with curl or wget to download files", s, err)
				}
				if !isRemote(x) {
					local = append(local, s)
					continue
				}
				name, err := remoteName(x)
				if err != nil {
					return "", false, err
				}
				rel := fmt.Sprintf("%s/%d/%s", addDir, fetched, name)
				fetched++
				if err := g.Fetch(x, rel); err != nil {
					return "", false, fmt.Errorf("ADD %s: %w", x, err)
				}
				remote = append(remote, rel)
			}
			if len(remote) == 0 {
				continue
			}
			var nl []string
			if len(local) > 0 {
				nl = append(nl, addLine("ADD", flags, append(local, dest), isJSON))
			}
			for _, r := range remote {
				nl = append(nl, addLine("COPY", flags, []string{r, dest}, isJSON))
			}
			repl[in.first] = nl
			for i := in.first; i <= in.last; i++ {
				drop[i] = true
			}
		}
	}
	if len(repl) == 0 {
		return text, false, nil
	}
	var res []string
	for i, l := range lines {
		res = append(res, repl[i]...)
		if !drop[i] {
			res = append(res, l)
		}
	}
	return strings.Join(res, "\n"), true, nil
}

// trigger applies an ONBUILD instruction inherited by a stage. Docker parses
// it as a small Dockerfile of its own.
func (v *dfVars) trigger(t string, global *dfVars) error {
	_, ins, esc, err := splitDockerfile(t)
	if err != nil {
		return err
	}
	for _, in := range ins {
		switch in.cmd {
		case "ADD":
			if addMayDownload(in.args) {
				return errors.New("it has an ONBUILD ADD that may download a file, which could reach this server's private network; use ONBUILD RUN with curl or wget instead")
			}
		case "ENV":
			v.setEnv(in.args, esc)
		case "ARG":
			v.setArg(in.args, esc, global)
		}
	}
	return nil
}

func addLine(cmd string, flags, paths []string, isJSON bool) string {
	parts := append([]string{cmd}, flags...)
	if isJSON {
		b, _ := json.Marshal(paths)
		return strings.Join(append(parts, string(b)), " ")
	}
	return strings.Join(append(parts, paths...), " ")
}

// remoteName is the file name Docker gives a downloaded file.
func remoteName(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("ADD %s: that isn't a valid URL", raw)
	}
	name := path.Base(u.Path)
	if strings.HasSuffix(u.Path, "/") || !dfFileName.MatchString(name) {
		return "", fmt.Errorf("ADD %s: the URL doesn't end in a plain file name; use RUN with curl or wget instead", raw)
	}
	return name, nil
}

package deploy

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Regression tests for the December 2026 security audit.

func TestAuditQueryRefusesClientCommands(t *testing.T) {
	for _, q := range []string{`\! id`, "  \\o /tmp/x", "\n\\copy t to '/tmp/x'"} {
		if _, err := cleanQuery(q); err == nil {
			t.Errorf("%q: psql meta-command accepted", q)
		}
	}
	if _, err := cleanQuery(`SELECT '\! not a command'`); err != nil {
		t.Errorf("backslash inside SQL refused: %v", err)
	}
	// The mysql client never sees the user's text, only its hex encoding.
	s := mysqlPrepared("SET SESSION max_execution_time=1000;", "SELECT 1;\nsystem id")
	if strings.Contains(s, "system") || strings.Contains(s, "SELECT 1") || !strings.Contains(s, "PREPARE sp_s FROM @sp_q") {
		t.Errorf("user text reaches the client: %s", s)
	}
}

func TestAuditRedisRefusesCLIOptions(t *testing.T) {
	for _, q := range []string{"-h evil -p 6379 PING", `"-r" -1 GET k`, "--eval /etc/passwd"} {
		if _, err := SplitRedisCommand(q); err == nil {
			t.Errorf("%q accepted", q)
		}
	}
	if _, err := SplitRedisCommand("GET -key"); err != nil {
		t.Errorf("dash in a later argument refused: %v", err)
	}
}

func TestAuditMongoRefusesJavaScriptAndWrites(t *testing.T) {
	for _, q := range []string{
		`db.users.find({ $where: "sleep(100)" })`,
		`db.users.find({ a: { $elemMatch: { $where: "1" } } })`,
		`db.users.aggregate([{ $group: { _id: 1, x: { $accumulator: {} } } }])`,
		`db.users.aggregate([{ $match: {} }, { $out: "x" }])`,
		`db.users.aggregate([{ "$merge": "x" }])`,
	} {
		if _, err := ParseMongoQuery(q); err == nil {
			t.Errorf("%s accepted", q)
		}
	}
	if _, err := ParseMongoQuery(`db.users.find({ age: { $gt: 30 } })`); err != nil {
		t.Errorf("plain find refused: %v", err)
	}
}

func TestAuditStaticDockerfileDoesNotFollowSymlinks(t *testing.T) {
	dir := t.TempDir()
	ctx := filepath.Join(dir, "repo")
	if err := os.Mkdir(ctx, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "panel.db")
	if err := os.WriteFile(target, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(dir, "new-file")
	for _, to := range []string{target, dangling} {
		if err := os.Symlink(to, filepath.Join(ctx, staticDockerfile)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := WriteStaticDockerfile(ctx, StaticOptions{}); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(filepath.Join(ctx, staticDockerfile)); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("generated Dockerfile isn't a regular file: %v", err)
		}
		os.Remove(filepath.Join(ctx, staticDockerfile))
	}
	if b, _ := os.ReadFile(target); string(b) != "precious" {
		t.Fatalf("symlink target was overwritten: %q", b)
	}
	if _, err := os.Stat(dangling); err == nil {
		t.Fatal("dangling symlink target was created")
	}
}

func TestAuditPathsRefuseControlCharacters(t *testing.T) {
	if _, err := CleanRelPath("dist\nRUN id"); err == nil {
		t.Error("newline accepted")
	}
}

func TestAuditNoLocalRetryForMissingImages(t *testing.T) {
	for _, msg := range []string{
		"pull access denied for 764c8a, repository does not exist or may require 'docker login'",
		`failed to resolve reference "docker.io/simplepanel/a_b:1": docker.io/simplepanel/a_b:1: not found`,
	} {
		if isRegistryPullError(errors.New(msg)) {
			t.Errorf("retrying with local images after: %s", msg)
		}
	}
	if !isRegistryPullError(errors.New("toomanyrequests: You have reached your pull rate limit")) {
		t.Error("rate limit no longer retried")
	}
}

func TestAuditDockerfileImages(t *testing.T) {
	refs, why := dockerfileImages("# syntax comment\nFROM --platform=linux/amd64 node:22 AS build\nRUN echo \\\n  hi\nFROM build AS second\nCOPY --from=build /a /b\nCOPY --from=0 /a /b\nCOPY --from=nginx:1.27 /etc/nginx /x\nFROM scratch\n")
	if why != "" || strings.Join(refs, ",") != "node:22,nginx:1.27" {
		t.Fatalf("got %v %q", refs, why)
	}
	for _, df := range []string{"ARG B=simplepanel/a_b:1\nFROM $B\n", "FROM x\nCOPY --from=${I} / /\n", "# escape=`\nFROM x\n", "FROM x\nONBUILD COPY --from=y / /\n"} {
		if _, why := dockerfileImages(df); why == "" {
			t.Errorf("%q: accepted", df)
		}
	}
}

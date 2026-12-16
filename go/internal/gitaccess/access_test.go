package gitaccess

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Agent-Field/agentfield/sdk/go/agent"
)

func fixture() *Access {
	return &Access{GitURL: "http://door:8787/git/7/github.com/", APIURL: "http://door:8787/api/7", Username: "x-access-token", Password: "job-seven-secret", Repo: "owner/repo"}
}
func wire(a *Access) map[string]any {
	b, _ := json.Marshal(a)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	return m
}
func TestValidation(t *testing.T) {
	for _, name := range []string{"git_url", "api_url", "username", "password", "repo"} {
		t.Run("missing_"+name, func(t *testing.T) {
			m := wire(fixture())
			delete(m, name)
			_, err := Parse(m, "https://github.com/owner/repo.git")
			if err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), fixture().Password) {
				t.Fatalf("validation: %v", err)
			}
		})
	}
	for _, name := range []string{"git_url", "api_url"} {
		for _, bad := range []string{"ssh://door/x", "file:///tmp/x", "https://user:secret@door/x", "https://door/x?secret=y", "http://door/x#y"} {
			m := wire(fixture())
			m[name] = bad
			if _, err := Parse(m, "https://github.com/owner/repo"); err == nil {
				t.Fatalf("accepted invalid %s", name)
			}
		}
	}
	for _, raw := range []any{nil, "oops", []any{}, map[string]any{"password": 123}} {
		if _, err := Parse(raw, "https://github.com/owner/repo"); err == nil {
			t.Fatalf("accepted malformed object")
		}
	}
	for _, repo := range []string{"https://github.com/owner/other", "http://github.com/owner/repo", "git@github.com:owner/repo.git", "https://evil/owner/repo"} {
		if _, err := Parse(wire(fixture()), repo); err == nil {
			t.Fatal("accepted mismatched repository")
		}
	}
	if _, err := Parse(wire(fixture()), "https://github.com/Owner/Repo.git"); err != nil {
		t.Fatal(err)
	}
}

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		m[k] = v
	}
	return m
}
func countEnv(env []string, key string) int {
	n := 0
	for _, e := range env {
		if k, _, _ := strings.Cut(e, "="); k == key {
			n++
		}
	}
	return n
}
func TestNoDoorEnvironmentGolden(t *testing.T) {
	env := []string{"PATH=/bin", "GH_TOKEN=shared", "GITHUB_TOKEN=other", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=x", "GIT_CONFIG_VALUE_0=y"}
	got := Environment(context.Background(), env)
	if !reflect.DeepEqual(got, env) || &got[0] != &env[0] {
		t.Fatal("non-door environment changed")
	}
}

func TestConcurrentGitEnvironmentsAndHelper(t *testing.T) {
	t.Setenv("GH_TOKEN", "shared-token")
	t.Setenv("GITHUB_TOKEN", "shared-token-2")
	var wg sync.WaitGroup
	for _, id := range []string{"seven", "eight"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			a := fixture()
			a.Password = "secret-" + id
			a.GitURL = "http://door:8787/git/" + id + "/github.com/"
			ctx := With(context.Background(), a)
			base := append(os.Environ(), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=color.ui", "GIT_CONFIG_VALUE_0=false")
			env := Environment(ctx, base)
			m := envMap(env)
			if _, ok := m["GH_TOKEN"]; ok {
				t.Error("GH_TOKEN leaked")
			}
			if _, ok := m["GITHUB_TOKEN"]; ok {
				t.Error("GITHUB_TOKEN leaked")
			}
			if m["GIT_CONFIG_KEY_1"] != "url."+a.GitURL+".insteadOf" || m["GIT_CONFIG_VALUE_1"] != "https://github.com/" || m["SWE_GIT_PASSWORD"] != a.Password {
				t.Error("wrong job environment")
			}
			for k, v := range m {
				if strings.HasPrefix(k, "GIT_CONFIG_") && strings.Contains(v, a.Password) {
					t.Error("password in git config")
				}
			}
			cmd := exec.Command("git", "credential", "fill")
			cmd.Env = env
			cmd.Stdin = strings.NewReader("url=" + a.GitURL + "owner/repo.git\n\n")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Errorf("helper failed: %v", err)
				return
			}
			if !strings.Contains(string(out), "password="+a.Password) || !strings.Contains(string(out), "username=x-access-token") {
				t.Error("helper did not return this job's access")
			}
			cmd = exec.Command("git", "credential", "fill")
			cmd.Env = env
			cmd.Stdin = strings.NewReader("url=http://another-host/repo\n\n")
			out, _ = cmd.CombinedOutput()
			if strings.Contains(string(out), a.Password) {
				t.Error("helper sent access to another host")
			}
			for _, arg := range cmd.Args {
				if strings.Contains(arg, a.Password) {
					t.Error("secret in args")
				}
			}
		}(id)
	}
	wg.Wait()
	if os.Getenv("GH_TOKEN") != "shared-token" {
		t.Fatal("process environment mutated")
	}
}

func TestEnterScopeCleanupAndNoForwardedCredential(t *testing.T) {
	old := executionContextFrom
	defer func() { executionContextFrom = old }()
	executionContextFrom = func(context.Context) agent.ExecutionContext { return agent.ExecutionContext{RunID: "test-doors"} }
	ctx, input, cleanup, err := Enter(context.Background(), map[string]any{"repo_url": "https://github.com/owner/repo", "git_access": wire(fixture())})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := input["git_access"]; ok {
		t.Fatal("access forwarded in input")
	}
	if From(ctx) == nil || From(context.Background()) == nil {
		t.Fatal("child scope lost doors")
	}
	bad := wire(fixture())
	bad["password"] = "different"
	if _, _, _, err := Enter(context.Background(), map[string]any{"repo_url": "https://github.com/owner/repo", "git_access": bad}); err == nil {
		t.Fatal("accepted conflicting scope")
	}
	cleanup()
	if _, _, _, err := Enter(context.Background(), map[string]any{}); err == nil {
		t.Fatal("late child fell back to shared credentials")
	}
	if From(context.Background()) != nil {
		t.Fatal("scope not cleared")
	}
}

func TestConcurrentRunScopeLookup(t *testing.T) {
	type idKey struct{}
	old := executionContextFrom
	defer func() { executionContextFrom = old }()
	executionContextFrom = func(ctx context.Context) agent.ExecutionContext {
		id, _ := ctx.Value(idKey{}).(string)
		return agent.ExecutionContext{RunID: id}
	}
	ready := sync.WaitGroup{}
	ready.Add(2)
	var wg sync.WaitGroup
	for _, id := range []string{"scoped-one", "scoped-two"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			ctx := context.WithValue(context.Background(), idKey{}, id)
			a := fixture()
			a.Password = id
			_, _, cleanup, err := Enter(ctx, map[string]any{"repo_url": "https://github.com/owner/repo", "git_access": wire(a)})
			ready.Done()
			ready.Wait()
			if err != nil {
				t.Error(err)
				return
			}
			defer cleanup()
			childCtx, _, _, err := Enter(ctx, map[string]any{"repo_path": "/worktree"})
			if err != nil {
				t.Error(err)
				return
			}
			if got := From(childCtx); got == nil || got.Password != id {
				t.Error("child received another run's access")
			}
		}(id)
	}
	wg.Wait()
}

func TestEnterSingleRepoConfigAndRefusesExternalExecutors(t *testing.T) {
	old := executionContextFrom
	defer func() { executionContextFrom = old }()
	executionContextFrom = func(context.Context) agent.ExecutionContext {
		return agent.ExecutionContext{RootWorkflowID: "config-repo-scope"}
	}
	input := map[string]any{"git_access": wire(fixture()), "config": map[string]any{"repos": []any{map[string]any{"repo_url": "https://github.com/owner/repo.git"}}}}
	ctx, _, cleanup, err := Enter(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if From(ctx) == nil {
		t.Fatal("config repository lost doors")
	}
	if _, _, _, err := Enter(ctx, map[string]any{"execute_fn_target": "other.coder"}); err == nil {
		t.Fatal("external executor could use shared access")
	}
	input["config"] = map[string]any{"repos": []any{map[string]any{}, map[string]any{}}}
	if _, _, _, err := Enter(context.Background(), input); err == nil {
		t.Fatal("accepted multiple repositories")
	}
}

func TestEnterRefusesUnscopedAccess(t *testing.T) {
	_, _, _, err := Enter(context.Background(), map[string]any{"repo_url": "https://github.com/owner/repo", "git_access": wire(fixture())})
	if err == nil || !strings.Contains(err.Error(), "run ID") || strings.Contains(err.Error(), fixture().Password) {
		t.Fatalf("unscoped error: %v", err)
	}
}

// Sealed keeps the door routing and token stripping, but no helper answers and
// no SWE_GIT_* value (inherited or new) reaches the process.
func TestSealedEnvironmentHasNoCredential(t *testing.T) {
	plain := []string{"PATH=/bin", "GH_TOKEN=shared"}
	if got := Sealed(context.Background(), plain); !reflect.DeepEqual(got, plain) || &got[0] != &plain[0] {
		t.Fatal("non-door sealed environment changed")
	}
	a := fixture()
	ctx := With(context.Background(), a)
	env := Sealed(ctx, append(os.Environ(), "GH_TOKEN=shared", "GITHUB_TOKEN=other", "SWE_GIT_PASSWORD=stale", "SWE_GIT_USERNAME=stale"))
	m := envMap(env)
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "SWE_GIT_PASSWORD", "SWE_GIT_USERNAME", "SWE_GIT_ORIGIN", "SWE_GIT_PATH"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s present in a sealed environment", k)
		}
	}
	for _, e := range env {
		if strings.Contains(e, a.Password) {
			t.Fatal("credential in a sealed environment")
		}
	}
	if m["GIT_TERMINAL_PROMPT"] != "0" {
		t.Error("sealed git may prompt")
	}
	routed := false
	for k, v := range m {
		if strings.HasPrefix(k, "GIT_CONFIG_KEY_") && v == "url."+a.GitURL+".insteadOf" {
			routed = true
		}
	}
	if !routed {
		t.Error("sealed git no longer points github.com at the door")
	}
	cmd := exec.Command("git", "credential", "fill")
	cmd.Env = env
	cmd.Stdin = strings.NewReader("url=" + a.GitURL + "owner/repo.git\n\n")
	out, _ := cmd.CombinedOutput()
	if strings.Contains(string(out), "password=") {
		t.Fatal("a sealed git received a credential")
	}
	if CanPush(ctx) || !CanPush(WithPush(ctx)) {
		t.Fatal("WithPush marker wrong")
	}
}

// authorFixture is fixture() with the job person's identity.
func authorFixture() *Access {
	a := fixture()
	a.AuthorName, a.AuthorEmail = "octo-dev", "octo-dev@users.noreply.github.com"
	return a
}

func TestParseKeepsValidAuthorFields(t *testing.T) {
	a, err := Parse(wire(authorFixture()), "https://github.com/owner/repo")
	if err != nil {
		t.Fatal(err)
	}
	if a.AuthorName != "octo-dev" || a.AuthorEmail != "octo-dev@users.noreply.github.com" {
		t.Fatalf("author fields lost: %q %q", a.AuthorName, a.AuthorEmail)
	}
	// Surrounding whitespace is trimmed, not rejected.
	m := wire(authorFixture())
	m["author_name"], m["author_email"] = "  octo-dev ", " octo-dev@users.noreply.github.com\t"
	if a, err = Parse(m, "https://github.com/owner/repo"); err != nil || a.AuthorName != "octo-dev" || a.AuthorEmail != "octo-dev@users.noreply.github.com" {
		t.Fatalf("author fields not trimmed: %q %q %v", a.AuthorName, a.AuthorEmail, err)
	}
	if s := a.String(); strings.Contains(s, a.Password) || strings.Contains(s, a.AuthorEmail) {
		t.Fatalf("String exposes access: %s", s)
	}
}

// An invalid author field clears both: a bad identity falls back to the
// container's and never fails the run.
func TestParseInvalidAuthorClearsBoth(t *testing.T) {
	long := strings.Repeat("n", 201)
	cases := map[string][2]string{
		"empty name":          {"", "octo-dev@users.noreply.github.com"},
		"blank name":          {"   ", "octo-dev@users.noreply.github.com"},
		"empty email":         {"octo-dev", ""},
		"email without at":    {"octo-dev", "octo-dev.users.noreply.github.com"},
		"name with NUL":       {"octo\x00dev", "octo-dev@users.noreply.github.com"},
		"email with NUL":      {"octo-dev", "octo\x00dev@users.noreply.github.com"},
		"name with newline":   {"octo\ndev", "octo-dev@users.noreply.github.com"},
		"email with carriage": {"octo-dev", "octo-dev\r@users.noreply.github.com"},
		"name too long":       {long, "octo-dev@users.noreply.github.com"},
		"email too long":      {"octo-dev", long + "@x"},
		"name without email":  {"octo-dev", ""},
		"email without name":  {"", "octo-dev@users.noreply.github.com"},
	}
	for name, fields := range cases {
		t.Run(name, func(t *testing.T) {
			m := wire(authorFixture())
			m["author_name"], m["author_email"] = fields[0], fields[1]
			a, err := Parse(m, "https://github.com/owner/repo")
			if err != nil {
				t.Fatalf("a bad identity failed the run: %v", err)
			}
			if a.AuthorName != "" || a.AuthorEmail != "" {
				t.Fatalf("invalid identity kept: %q %q", a.AuthorName, a.AuthorEmail)
			}
		})
	}
}

// Old callers send neither field: nothing changes, and the fields stay off the wire.
func TestParseAbsentAuthorFields(t *testing.T) {
	m := wire(fixture())
	if _, ok := m["author_name"]; ok {
		t.Fatal("absent author_name marshaled")
	}
	if _, ok := m["author_email"]; ok {
		t.Fatal("absent author_email marshaled")
	}
	a, err := Parse(m, "https://github.com/owner/repo")
	if err != nil || a.AuthorName != "" || a.AuthorEmail != "" {
		t.Fatalf("absent author fields changed: %q %q %v", a.AuthorName, a.AuthorEmail, err)
	}
}

// In door mode the job person's identity replaces the container's, including
// an image ENV such as GIT_AUTHOR_NAME="SWE-AF", for both Environment and Sealed.
func TestEnvironmentSetsJobIdentity(t *testing.T) {
	identity := map[string]string{"GIT_AUTHOR_NAME": "octo-dev", "GIT_AUTHOR_EMAIL": "octo-dev@users.noreply.github.com", "GIT_COMMITTER_NAME": "octo-dev", "GIT_COMMITTER_EMAIL": "octo-dev@users.noreply.github.com"}
	for name, build := range map[string]func(context.Context, []string) []string{"Environment": Environment, "Sealed": Sealed} {
		t.Run(name, func(t *testing.T) {
			ctx := With(context.Background(), authorFixture())
			env := build(ctx, []string{"PATH=/bin", "GIT_AUTHOR_NAME=SWE-AF", "GIT_AUTHOR_EMAIL=swe-af@agentfield.ai", "GIT_COMMITTER_NAME=stale", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=x", "GIT_CONFIG_VALUE_0=y"})
			m := envMap(env)
			for k, want := range identity {
				if m[k] != want {
					t.Errorf("%s=%q, want %q", k, m[k], want)
				}
			}
			// Each variable appears exactly once.
			for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
				if n := countEnv(env, k); n != 1 {
					t.Errorf("%s appears %d times", k, n)
				}
			}
			// git itself reads the identity from this environment.
			// GIT_CONFIG_N in this test env is a stand-in, so drop it for the probe.
			cmd := exec.Command("git", "var", "GIT_AUTHOR_IDENT")
			cmd.Env = append(append([]string{}, env...), "GIT_CONFIG_COUNT=0")
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.HasPrefix(string(out), "octo-dev <octo-dev@users.noreply.github.com> ") {
				t.Errorf("git author ident from env: %q %v", out, err)
			}
			// A real commit under the node's own -c user.* fallback still carries the
			// job person: git reads GIT_AUTHOR_* / GIT_COMMITTER_* ahead of -c.
			repo := t.TempDir()
			run := func(exe string, args ...string) string {
				cmd := exec.Command(exe, args...)
				cmd.Env = append(append([]string{}, env...), "GIT_CONFIG_COUNT=0")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s %v: %v\n%s", exe, args, err, out)
				}
				return string(out)
			}
			run("git", "init", "-q", repo)
			if err := os.WriteFile(filepath.Join(repo, "f"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			run("git", "-C", repo, "add", "f")
			run("git", "-C", repo, "-c", "user.name=SWE-AF", "-c", "user.email=swe-af@agentfield.ai", "commit", "-q", "-m", "door commit")
			for _, ident := range []string{"GIT_AUTHOR_IDENT", "GIT_COMMITTER_IDENT"} {
				if got := run("git", "-C", repo, "var", ident); !strings.HasPrefix(got, "octo-dev <octo-dev@users.noreply.github.com> ") {
					t.Errorf("committed %s = %q, want octo-dev", ident, got)
				}
			}
			// An identity present only as an image ENV is not enough: both
			// fields must come from the job.
			noAuthor := With(context.Background(), fixture())
			if m := envMap(build(noAuthor, []string{"PATH=/bin", "GIT_AUTHOR_NAME=SWE-AF"})); m["GIT_AUTHOR_NAME"] != "SWE-AF" || m["GIT_COMMITTER_NAME"] != "" {
				t.Errorf("no author fields but identity variables changed: %v", m)
			}
		})
	}
}

// Ended-run markers are pruned once older than endedScopeKeep (a week), so a node that serves
// many runs does not keep one entry per run forever.
func TestEndedScopesArePruned(t *testing.T) {
	start := time.Now()
	nowFn = func() time.Time { return start }
	t.Cleanup(func() { nowFn = time.Now; endedScopes.Delete("old-run"); endedScopes.Delete("new-run") })
	markEnded("old-run")
	nowFn = func() time.Time { return start.Add(endedScopeKeep + time.Minute) }
	markEnded("new-run")
	if _, ok := endedScopes.Load("old-run"); ok {
		t.Fatal("an ended run older than a day was kept")
	}
	if _, ok := endedScopes.Load("new-run"); !ok {
		t.Fatal("the run that just ended lost its marker")
	}
}

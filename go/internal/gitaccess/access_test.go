package gitaccess

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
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

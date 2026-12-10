package harnessx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Agent-Field/agentfield/sdk/go/harness"

	"github.com/Agent-Field/SWE-AF/go/internal/gitaccess"
)

func TestNoDoorHarnessOptionsGolden(t *testing.T) {
	t.Setenv("SWE_FENCE", "")
	opts := harness.Options{Provider: "aforge", BinPath: "/original/codeaf", SystemPrompt: "exact system prompt\n", Cwd: "/repo", Env: map[string]string{"GH_TOKEN": "shared", "GITHUB_TOKEN": "also-shared", "KEEP": "yes"}}
	m := &mockHarness{fn: func(context.Context, string, map[string]any, any, harness.Options) (*harness.Result, error) {
		return &harness.Result{}, nil
	}}
	if _, _, err := Run[seededResult](context.Background(), m, "exact task prompt\n", opts); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m.gotOpts, opts) || m.gotPrompt != "exact task prompt\n" {
		t.Fatal("standalone harness options/prompt changed")
	}
}

func TestDoorHarnessConcurrentChildrenStripSharedTokens(t *testing.T) {
	t.Setenv("GH_TOKEN", "shared-token")
	t.Setenv("GITHUB_TOKEN", "other-shared-token")
	dir := t.TempDir()
	real := filepath.Join(dir, "codeaf")
	// This is the agent executable the launcher starts. Its own child inherits
	// exactly the same stripped environment and can use the credential helper.
	probe := `#!/bin/sh
test "${GH_TOKEN+x}" != x || exit 21
test "${GITHUB_TOKEN+x}" != x || exit 22
sh -c 'test "${GH_TOKEN+x}" != x && test "${GITHUB_TOKEN+x}" != x' || exit 23
printf '%s\n' "$SWE_GIT_PASSWORD"
`
	if err := os.WriteFile(real, []byte(probe), 0700); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, id := range []string{"one", "two"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			a := &gitaccess.Access{GitURL: "http://door/git/" + id + "/github.com/", APIURL: "http://door/api/" + id, Repo: "o/r", Username: "x-access-token", Password: "job-" + id}
			base := harness.Options{Provider: "codeaf", BinPath: real, Env: map[string]string{"GH_TOKEN": "override-shared", "GITHUB_TOKEN": "override-other", "KEEP": "yes"}}
			opts, cleanup, err := doorHarness(gitaccess.WithPush(gitaccess.With(context.Background(), a)), base)
			if err != nil {
				t.Error(err)
				return
			}
			defer cleanup()
			data, err := os.ReadFile(opts.BinPath)
			if err != nil {
				t.Error(err)
				return
			}
			if strings.Contains(string(data), a.Password) {
				t.Error("launcher contains access")
			}
			cmd := exec.Command(opts.BinPath, "exec", "--json")
			cmd.Env = os.Environ()
			for k, v := range opts.Env {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Errorf("agent child failed: %v", err)
				return
			}
			if string(out) != "job-"+id+"\n" {
				t.Error("agent received another job's access")
			}
			if base.Env["GH_TOKEN"] != "override-shared" {
				t.Error("caller environment mutated")
			}
			launcherDir := filepath.Dir(opts.BinPath)
			cleanup()
			if _, err := os.Stat(launcherDir); !os.IsNotExist(err) {
				t.Error("launcher not removed")
			}
		}(id)
	}
	wg.Wait()
	if os.Getenv("GH_TOKEN") != "shared-token" {
		t.Fatal("parent environment mutated")
	}
}

func TestDoorHarnessHonorsSDKBinaryPinsWithoutProbing(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "custom-engine")
	marker := filepath.Join(dir, "ran")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\ntouch \"$SWE_TEST_ENGINE_MARKER\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SWE_TEST_ENGINE_MARKER", marker)
	t.Setenv("CODEAF_BIN", binary)
	t.Setenv("AFORGE_BIN", "")
	ctx := gitaccess.With(context.Background(), &gitaccess.Access{GitURL: "http://door/git/1/github.com/", Password: "job", Username: "x-access-token"})
	opts, cleanup, err := doorHarness(ctx, harness.Options{Provider: "aforge"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if opts.Env["SWE_GIT_HARNESS_BINARY"] != binary || opts.Provider != "codeaf" {
		t.Fatal("CodeAF binary pin lost")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("binary discovery executed a probe")
	}
	t.Setenv("AFORGE_BIN", binary)
	opts, cleanupLegacy, err := doorHarness(ctx, harness.Options{Provider: "aforge"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupLegacy()
	if opts.Env["SWE_GIT_HARNESS_BINARY"] != binary || opts.Provider != "aforge" {
		t.Fatal("legacy aforge binary pin lost")
	}
}

// An agent that does not push (every role but the CI fixer and PR resolver)
// starts with neither the shared tokens nor the job's credential.
func TestDoorHarnessWithoutPushIsSealed(t *testing.T) {
	t.Setenv("GH_TOKEN", "shared-token")
	dir := t.TempDir()
	real := filepath.Join(dir, "codeaf")
	probe := `#!/bin/sh
test "${GH_TOKEN+x}" != x || exit 21
test "${SWE_GIT_PASSWORD+x}" != x || exit 24
test "${SWE_GIT_USERNAME+x}" != x || exit 25
printf 'sealed\n'
`
	if err := os.WriteFile(real, []byte(probe), 0700); err != nil {
		t.Fatal(err)
	}
	a := &gitaccess.Access{GitURL: "http://door/git/1/github.com/", APIURL: "http://door/api/1", Repo: "o/r", Username: "x-access-token", Password: "job-secret"}
	opts, cleanup, err := doorHarness(gitaccess.With(context.Background(), a), harness.Options{Provider: "codeaf", BinPath: real})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for k, v := range opts.Env {
		if strings.Contains(v, a.Password) {
			t.Fatalf("sealed agent environment carries the credential in %s", k)
		}
	}
	cmd := exec.Command(opts.BinPath)
	cmd.Env = os.Environ()
	for k, v := range opts.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != "sealed\n" {
		t.Fatalf("sealed agent: %v %q", err, out)
	}
}

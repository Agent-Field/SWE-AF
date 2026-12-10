package orch

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/Agent-Field/SWE-AF/go/internal/gitaccess"
)

func TestDoorProcessProbe(t *testing.T) {
	if os.Getenv("SWE_TEST_DOOR_PROCESS") != "1" {
		return
	}
	env := os.Environ()
	sort.Strings(env)
	_ = json.NewEncoder(os.Stdout).Encode(sha256.Sum256([]byte(strings.Join(env, "\n"))))
	os.Exit(0)
}

func TestNoDoorGitAndGHInvocationGolden(t *testing.T) {
	t.Setenv("SWE_TEST_DOOR_PROCESS", "1")
	t.Setenv("GH_TOKEN", "shared-token")
	t.Setenv("GITHUB_TOKEN", "shared-token-2")
	old := commandContext
	defer func() { commandContext = old }()
	dir := t.TempDir()
	for _, tc := range []struct {
		bin  string
		args []string
		run  func(context.Context, string, ...string) cmdResult
	}{
		{"git", []string{"fetch", "origin"}, runGit},
		{"gh", []string{"pr", "create", "--base", "main", "--head", "feature", "--title", "Title", "--body", "Body"}, runGH},
	} {
		var child *exec.Cmd
		commandContext = func(ctx context.Context, bin string, args ...string) *exec.Cmd {
			if bin != tc.bin || !reflect.DeepEqual(args, tc.args) {
				t.Fatalf("invocation changed: %q %q", bin, args)
			}
			child = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDoorProcessProbe$")
			return child
		}
		r := tc.run(context.Background(), dir, tc.args...)
		if r.ExitCode != 0 {
			t.Fatalf("%s child failed", tc.bin)
		}
		if child.Env != nil || child.Dir != dir {
			t.Fatal("standalone command environment or directory changed")
		}
		env := child.Environ()
		sort.Strings(env)
		want := sha256.Sum256([]byte(strings.Join(env, "\n")))
		var got [32]byte
		if json.Unmarshal([]byte(r.Stdout), &got) != nil || got != want {
			t.Fatal("standalone child environment changed")
		}
	}
}

func TestDoorGitChildInvocationAndTokens(t *testing.T) {
	t.Setenv("SWE_TEST_DOOR_PROCESS", "1")
	t.Setenv("GH_TOKEN", "shared")
	t.Setenv("GITHUB_TOKEN", "shared")
	a := &gitaccess.Access{GitURL: "http://door/git/7/github.com/", APIURL: "http://door/api/7", Repo: "o/r", Username: "x-access-token", Password: "job-password"}
	ctx := gitaccess.With(context.Background(), a)
	old := commandContext
	defer func() { commandContext = old }()
	var child *exec.Cmd
	commandContext = func(ctx context.Context, bin string, args ...string) *exec.Cmd {
		if bin != "git" || !reflect.DeepEqual(args, []string{"clone", "https://github.com/o/r.git", "checkout"}) {
			t.Fatal("git arguments changed")
		}
		for _, arg := range args {
			if strings.Contains(arg, a.Password) {
				t.Fatal("password in argument")
			}
		}
		child = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDoorProcessProbe$")
		return child
	}
	if r := runGit(ctx, "", "clone", "https://github.com/o/r.git", "checkout"); r.ExitCode != 0 {
		t.Fatal("child failed")
	}
	var sawRewrite, sawHelper bool
	for _, e := range child.Env {
		if strings.HasPrefix(e, "GH_TOKEN=") || strings.HasPrefix(e, "GITHUB_TOKEN=") {
			t.Fatal("shared token leaked")
		}
		if strings.Contains(e, "url."+a.GitURL+".insteadOf") {
			sawRewrite = true
		}
		if strings.Contains(e, "SWE_GIT_PASSWORD") && !strings.HasPrefix(e, "SWE_GIT_PASSWORD=") {
			sawHelper = true
		}
	}
	if !sawRewrite || !sawHelper {
		t.Fatal("git rewrite/helper missing")
	}
}

func TestMalformedDoorsFailBeforeAnyWork(t *testing.T) {
	for _, h := range []Handler{Build, BuildIssue, ResolveHandler} {
		_, err := h(context.Background(), &Deps{}, map[string]any{"git_access": map[string]any{"password": "do-not-echo"}, "repo_url": "https://github.com/o/r"})
		if err == nil || !strings.Contains(err.Error(), "git_access") || strings.Contains(err.Error(), "do-not-echo") {
			t.Fatalf("unclear validation: %v", err)
		}
	}
}

type doorTransport func(*http.Request) (*http.Response, error)

func (f doorTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDoorGHUsesAPIAndNeverSpawnsGH(t *testing.T) {
	a := &gitaccess.Access{APIURL: "http://door/api/7", Repo: "owner/repo", Password: "own-access"}
	ctx := gitaccess.With(context.Background(), a)
	oldTransport := http.DefaultTransport
	oldCommand := commandContext
	defer func() { http.DefaultTransport = oldTransport; commandContext = oldCommand }()
	commandContext = func(context.Context, string, ...string) *exec.Cmd { t.Fatal("door mode spawned gh"); return nil }
	http.DefaultTransport = doorTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.URL.String() != "http://door/api/7/repos/owner/repo/pulls" || r.Header.Get("Authorization") != "Bearer own-access" {
			t.Fatal("wrong API invocation")
		}
		rr := httptest.NewRecorder()
		rr.WriteHeader(201)
		_, _ = io.WriteString(rr, `{"html_url":"https://github.com/owner/repo/pull/12"}`)
		res := rr.Result()
		res.Request = r
		return res, nil
	})
	r := runGH(ctx, "/repo", "pr", "create", "--base", "main", "--head", "feature", "--title", "Title", "--body", "Body")
	if r.ExitCode != 0 || r.Stdout != "https://github.com/owner/repo/pull/12\n" {
		t.Fatalf("API result: %v", r)
	}
}

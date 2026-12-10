package orch

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Agent-Field/SWE-AF/go/internal/config"
	"github.com/Agent-Field/SWE-AF/go/internal/gitaccess"
)

// This test needs only loopback. Restricted sandboxes which forbid bind skip
// it explicitly; the client/command/environment tests do not require a socket.
func TestDoorClonePushAndPRSmartHTTP(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("local smart-HTTP fixture cannot bind loopback: %v", err)
	}
	// Fix the git wire protocol so the complete audited sequence is stable.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.version")
	t.Setenv("GIT_CONFIG_VALUE_0", "0")
	t.Setenv("GH_TOKEN", "shared-token-must-never-be-used")
	t.Setenv("GITHUB_TOKEN", "shared-token-must-never-be-used")
	root := t.TempDir()
	seed := filepath.Join(root, "seed")
	bare := filepath.Join(root, "owner", "repo.git")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
		return strings.TrimSpace(string(out))
	}
	_ = os.MkdirAll(seed, 0755)
	_ = os.MkdirAll(filepath.Dir(bare), 0755)
	git(seed, "init", "-b", "main")
	git(seed, "config", "user.name", "Test")
	git(seed, "config", "user.email", "test@example.com")
	_ = os.WriteFile(filepath.Join(seed, "file.txt"), []byte("base\n"), 0644)
	git(seed, "add", "file.txt")
	git(seed, "commit", "-m", "base")
	git(root, "clone", "--bare", seed, bare)
	git(root, "--git-dir", bare, "config", "http.receivepack", "true")
	execPath := git(root, "--exec-path")
	backend := &cgi.Handler{Path: filepath.Join(execPath, "git-http-backend"), Root: "/git/7/github.com", Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=job-seven"}}
	var mu sync.Mutex
	var requests []string
	const password = "own-job-access"
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := "none"
		if u, p, ok := r.BasicAuth(); ok {
			if u != "x-access-token" || p != password {
				t.Error("wrong git access")
			}
			kind = "basic"
		} else if r.Header.Get("Authorization") == "Bearer "+password {
			kind = "bearer"
		}
		for _, values := range r.Header {
			for _, v := range values {
				if strings.Contains(v, "shared-token") {
					t.Error("shared token in request")
				}
			}
		}
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.RequestURI()+" "+kind)
		mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/git/") {
			if kind != "basic" {
				w.Header().Set("WWW-Authenticate", `Basic realm="job"`)
				w.WriteHeader(401)
				return
			}
			backend.ServeHTTP(w, r)
			return
		}
		if kind != "bearer" {
			t.Error("missing door bearer")
			w.WriteHeader(403)
			return
		}
		switch r.URL.Path {
		case "/api/7/repos/owner/repo/pulls":
			if r.Method != "POST" {
				t.Error("wrong PR method")
			}
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b["base"] != "main" || b["head"] != "feature/change" || b["title"] != "Change file" || !strings.Contains(fmt.Sprint(b["body"]), "Closes #9") {
				t.Errorf("PR body: %v", b)
			}
			w.WriteHeader(201)
			_, _ = fmt.Fprint(w, `{"html_url":"https://github.com/owner/repo/pull/12"}`)
		case "/api/7/repos/owner/repo/pulls/12/comments/31/replies":
			if r.Method != "POST" {
				t.Error("wrong reply method")
			}
			_, _ = fmt.Fprint(w, `{}`)
		case "/api/7/graphql":
			var b struct {
				Query     string
				Variables map[string]any
			}
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b.Query != `mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{id isResolved}}}` || b.Variables["id"] != "thread-node" {
				t.Error("wrong GraphQL operation")
			}
			_, _ = fmt.Fprint(w, `{"data":{}}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	srv := httptest.NewUnstartedServer(h)
	_ = srv.Listener.Close()
	srv.Listener = listener
	srv.Start()
	defer srv.Close()
	a, err := gitaccess.Parse(map[string]any{"git_url": srv.URL + "/git/7/github.com/", "api_url": srv.URL + "/api/7", "username": "x-access-token", "password": password, "repo": "owner/repo"}, "https://github.com/owner/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	ctx := gitaccess.With(context.Background(), a)
	app := &mockApp{handler: func(context.Context, string, map[string]any) (map[string]any, error) {
		t.Error("door build invoked a PR agent prompt")
		return nil, nil
	}}
	deps := &Deps{App: app}
	cfg, _ := config.LoadBuildConfig(nil)
	cfg.RepoURL = "https://github.com/owner/repo.git"
	cfg.EnableGithubPR = true
	cfg.CheckCI = false
	cfg.GithubPRBase = "main"
	checkout := filepath.Join(root, "checkout")
	if err := prepareSingleRepo(ctx, deps, cfg, checkout); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"config", "user.name", "Test"}, {"config", "user.email", "test@example.com"}, {"checkout", "-b", "feature/change"}} {
		if r := runGit(ctx, checkout, args...); r.ExitCode != 0 {
			t.Fatal(r.Stderr)
		}
	}
	_ = os.WriteFile(filepath.Join(checkout, "file.txt"), []byte("changed\n"), 0644)
	for _, args := range [][]string{{"add", "file.txt"}, {"commit", "-m", "change"}} {
		if r := runGit(ctx, checkout, args...); r.ExitCode != 0 {
			t.Fatal(r.Stderr)
		}
	}
	prs, _, _ := singleRepoPROutcome(ctx, deps, cfg, nil, map[string]any{"integration_branch": "feature/change", "remote_url": cfg.RepoURL}, map[string]any{}, checkout, "", "Resolve GitHub issue #9: Change file\nCloses #9", "Changed the file.", "", "", "", true)
	if len(prs) != 1 || prs[0].PRNumber != 12 {
		t.Fatalf("PR outcome: %v", prs)
	}
	posted := postThreadRepliesAndResolve(ctx, checkout, 12, []map[string]any{{"comment_id": 31, "thread_id": "thread-node", "addressed": true, "note": "Fixed."}})
	if len(posted) != 1 || posted[0]["resolved"] != true {
		t.Fatalf("thread outcome: %v", posted)
	}
	if got := git(checkout, "remote", "get-url", "origin"); got != cfg.RepoURL {
		t.Fatalf("remote persisted rewritten URL: %q", got)
	}
	data, _ := os.ReadFile(filepath.Join(checkout, ".git", "config"))
	if strings.Contains(string(data), password) {
		t.Fatal("password persisted in git config")
	}
	if git(root, "--git-dir", bare, "rev-parse", "refs/heads/feature/change") != git(checkout, "rev-parse", "HEAD") {
		t.Fatal("push did not land")
	}
	want := []string{
		"GET /git/7/github.com/owner/repo.git/info/refs?service=git-upload-pack none",
		"GET /git/7/github.com/owner/repo.git/info/refs?service=git-upload-pack basic",
		"POST /git/7/github.com/owner/repo.git/git-upload-pack basic",
		"GET /git/7/github.com/owner/repo.git/info/refs?service=git-receive-pack none",
		"GET /git/7/github.com/owner/repo.git/info/refs?service=git-receive-pack basic",
		"POST /git/7/github.com/owner/repo.git/git-receive-pack basic",
		"POST /api/7/repos/owner/repo/pulls bearer",
		"POST /api/7/repos/owner/repo/pulls/12/comments/31/replies bearer",
		"POST /api/7/graphql bearer",
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(requests, want) {
		t.Fatalf("request sequence:\n%s\nwant:\n%s", strings.Join(requests, "\n"), strings.Join(want, "\n"))
	}
}

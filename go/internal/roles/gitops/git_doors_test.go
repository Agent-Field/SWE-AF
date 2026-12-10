package gitops

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Agent-Field/SWE-AF/go/internal/gitaccess"
	"github.com/Agent-Field/SWE-AF/go/internal/schemas"
)

type doorTransport func(*http.Request) (*http.Response, error)

func (f doorTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDoorPRRoleUsesGitAndAPINeverTheSharedTokenPrompt(t *testing.T) {
	t.Setenv("SWE_STRICT_BUILD", "")
	t.Setenv("GH_TOKEN", "shared")
	t.Setenv("GITHUB_TOKEN", "shared")
	dir := t.TempDir()
	script := `#!/bin/sh
test "${GH_TOKEN+x}" != x || exit 21
test "${GITHUB_TOKEN+x}" != x || exit 22
test "$1 $2 $3 $4 $5" = "push -u origin feature " || exit 23
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx := gitaccess.With(context.Background(), &gitaccess.Access{GitURL: "http://door/git/7/github.com/", APIURL: "http://door/api/7", Repo: "o/r", Username: "x-access-token", Password: "job-access"})
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	http.DefaultTransport = doorTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.URL.Path != "/api/7/repos/o/r/pulls" || r.Header.Get("Authorization") != "Bearer job-access" {
			t.Error("wrong API request")
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["title"] != "Title" || body["body"] != "Summary\n\nCloses #9" {
			t.Error("wrong PR content")
		}
		rr := httptest.NewRecorder()
		rr.WriteHeader(201)
		_, _ = io.WriteString(rr, `{"html_url":"https://github.com/o/r/pull/12"}`)
		res := rr.Result()
		res.Request = r
		return res, nil
	})
	app := &mockApp{}
	out, err := RunGitHubPR(ctx, &Deps{App: app}, map[string]any{"repo_path": dir, "integration_branch": "feature", "base_branch": "main", "goal": "Resolve GitHub issue #9: Title\nCloses #9", "build_summary": "Summary"})
	if err != nil {
		t.Fatal(err)
	}
	pr := out.(schemas.GitHubPRResult)
	if !pr.Success || pr.PRNumber != 12 || app.calls != 0 {
		t.Fatalf("door role result success=%v, PR=%d, harness calls=%d", pr.Success, pr.PRNumber, app.calls)
	}
	if strings.Contains(app.lastPrompt, "GH_TOKEN") {
		t.Fatal("standalone token prompt sent")
	}
}

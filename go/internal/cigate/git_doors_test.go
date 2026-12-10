package cigate

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Agent-Field/SWE-AF/go/internal/gitaccess"
)

type doorTransport func(*http.Request) (*http.Response, error)

func (f doorTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDoorCIWatchAndReadyUseAPI(t *testing.T) {
	t.Setenv("GH_TOKEN", "shared-token")
	t.Setenv("GITHUB_TOKEN", "shared-token")
	ctx := gitaccess.With(context.Background(), &gitaccess.Access{APIURL: "http://door/api/7", Repo: "o/r", Password: "job-access"})
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	var paths []string
	http.DefaultTransport = doorTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer job-access" {
			t.Error("wrong access")
		}
		paths = append(paths, r.Method+" "+r.URL.RequestURI())
		body := ""
		switch {
		case strings.HasSuffix(r.URL.Path, "/pulls/12"):
			body = `{"head":{"sha":"abc"},"node_id":"node"}`
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			body = `{"check_runs":[{"name":"test","status":"completed","conclusion":"success","head_sha":"abc"}]}`
		case strings.HasSuffix(r.URL.Path, "/statuses"):
			body = `[]`
		case r.URL.Path == "/api/7/graphql":
			body = `{"data":{}}`
		default:
			t.Errorf("unexpected endpoint: %s", r.URL.Path)
		}
		rr := httptest.NewRecorder()
		_, _ = io.WriteString(rr, body)
		res := rr.Result()
		res.Request = r
		return res, nil
	})
	result := WatchPRChecks(ctx, t.TempDir(), 12, 0, 1, "abc")
	if result.Status != "passed" {
		t.Fatalf("watch: %v", result)
	}
	if ok, msg := MarkPRReady(ctx, "/repo", 12); !ok {
		t.Fatalf("ready: %s", msg)
	}
	if len(paths) != 5 || paths[4] != "POST /api/7/graphql" {
		t.Fatalf("API sequence: %v", paths)
	}
}

func TestDoorCIRefusalSurfacesSentence(t *testing.T) {
	ctx := gitaccess.With(context.Background(), &gitaccess.Access{APIURL: "http://door/api", Repo: "o/r", Password: "job-access"})
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	const sentence = "This job's GitHub API door opens its own repository's pull requests only."
	http.DefaultTransport = doorTransport(func(r *http.Request) (*http.Response, error) {
		rr := httptest.NewRecorder()
		rr.WriteHeader(403)
		_, _ = io.WriteString(rr, sentence)
		res := rr.Result()
		res.Request = r
		return res, nil
	})
	result := WatchPRChecks(ctx, t.TempDir(), 12, 0, 1, "")
	if result.Status != "error" || !strings.Contains(result.Summary, sentence) {
		t.Fatalf("watch refusal: %v", result)
	}
}

// In a door run a failed log fetch hands the fixer nothing, never the error.
func TestDoorFailedLogFetchIsNotALog(t *testing.T) {
	orig := execCommand
	t.Cleanup(func() { execCommand = orig })
	execCommand = func(context.Context, []string, string) commandResult {
		return commandResult{Stderr: "GitHub door: HTTP 502 redirect refused", ReturnCode: 1}
	}
	a := &gitaccess.Access{GitURL: "http://door/git/1/github.com/", APIURL: "http://door/api/1", Repo: "o/r", Username: "x-access-token", Password: "p"}
	if got := fetchFailedLogs(gitaccess.With(context.Background(), a), "/repo", "42"); got != "" {
		t.Fatalf("door error passed off as a log: %q", got)
	}
	if got := fetchFailedLogs(context.Background(), "/repo", "42"); got == "" {
		t.Fatal("standalone fetch no longer shows gh's error")
	}
}

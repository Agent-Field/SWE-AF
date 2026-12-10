package gitaccess

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type exchange struct {
	method, path, body, reply string
	code                      int
}

// httptest's recorder exercises the fake door without needing a TCP listener.
func fakeClient(t *testing.T, steps []exchange) (*Client, func()) {
	t.Helper()
	index := 0
	c := NewClient(fixture())
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if index >= len(steps) {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(500)
			return
		}
		s := steps[index]
		index++
		if r.Method != s.method || r.URL.RequestURI() != s.path {
			t.Errorf("request %d: %s %s, want %s %s", index, r.Method, r.URL.RequestURI(), s.method, s.path)
		}
		if r.Header.Get("Authorization") != "Bearer "+fixture().Password {
			t.Error("wrong job bearer")
		}
		if strings.Contains(r.Header.Get("Authorization"), "shared") || r.Header.Get("GH_TOKEN") != "" {
			t.Error("shared GitHub access leaked")
		}
		b, _ := io.ReadAll(r.Body)
		if s.body != "" {
			var got, want any
			if json.Unmarshal(b, &got) != nil || json.Unmarshal([]byte(s.body), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("body: %s, want %s", b, s.body)
			}
		} else if len(b) != 0 {
			t.Errorf("unexpected body: %s", b)
		}
		code := s.code
		if code == 0 {
			code = 200
		}
		w.WriteHeader(code)
		_, _ = io.WriteString(w, s.reply)
	})
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, r)
		res := rr.Result()
		res.Request = r
		return res, nil
	})
	return c, func() {
		t.Helper()
		if index != len(steps) {
			t.Errorf("got %d requests, want %d", index, len(steps))
		}
	}
}

func TestGitHubDoorOperations(t *testing.T) {
	t.Setenv("GH_TOKEN", "shared-token")
	t.Setenv("GITHUB_TOKEN", "shared-token")
	tests := []struct {
		name  string
		args  []string
		steps []exchange
		want  string
	}{
		{"create", []string{"pr", "create", "--base", "main", "--head", "feature", "--title", "Fix issue", "--body", "Closes #9"}, []exchange{{"POST", "/api/7/repos/owner/repo/pulls", `{"base":"main","head":"feature","title":"Fix issue","body":"Closes #9"}`, `{"html_url":"https://github.com/owner/repo/pull/12"}`, 201}}, "https://github.com/owner/repo/pull/12\n"},
		{"view", []string{"pr", "view", "12", "--json", "body", "--jq", ".body"}, []exchange{{"GET", "/api/7/repos/owner/repo/pulls/12", "", `{"body":"Existing body"}`, 200}}, "Existing body"},
		{"edit", []string{"pr", "edit", "12", "--body", "Updated body"}, []exchange{{"PATCH", "/api/7/repos/owner/repo/pulls/12", `{"body":"Updated body"}`, `{}`, 200}}, ""},
		{"reply", []string{"api", "-X", "POST", "repos/:owner/:repo/pulls/12/comments/31/replies", "-f", "body=Fixed it"}, []exchange{{"POST", "/api/7/repos/owner/repo/pulls/12/comments/31/replies", `{"body":"Fixed it"}`, `{}`, 201}}, "{}"},
		{"resolve", []string{"api", "graphql", "-f", "query=mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{isResolved}}}", "-f", "id=thread-node"}, []exchange{{"POST", "/api/7/graphql", `{"query":"mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{id isResolved}}}","variables":{"id":"thread-node"}}`, `{"data":{}}`, 200}}, `{"data":{}}`},
		{"ready", []string{"pr", "ready", "12"}, []exchange{{"GET", "/api/7/repos/owner/repo/pulls/12", "", `{"node_id":"pr-node"}`, 200}, {"POST", "/api/7/graphql", `{"query":"mutation($id:ID!){markPullRequestReadyForReview(input:{pullRequestId:$id}){pullRequest{isDraft headRefOid}}}","variables":{"id":"pr-node"}}`, `{"data":{}}`, 200}}, `{"data":{}}`},
		{"failed_logs", []string{"run", "view", "77", "--log-failed"}, []exchange{{"GET", "/api/7/repos/owner/repo/actions/runs/77/jobs?per_page=100&page=1", "", `{"jobs":[{"id":91,"name":"test","conclusion":"failure"},{"id":92,"conclusion":"success"}]}`, 200}, {"GET", "/api/7/repos/owner/repo/actions/jobs/91/logs", "", "test failed", 200}}, "test\ntest failed\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, done := fakeClient(t, tt.steps)
			defer done()
			out, err := c.command(context.Background(), tt.args)
			if err != nil || string(out) != tt.want {
				t.Fatalf("output %q, error %v", out, err)
			}
		})
	}
}

func TestChecksShapeAndStatuses(t *testing.T) {
	c, done := fakeClient(t, []exchange{
		{"GET", "/api/7/repos/owner/repo/pulls/12", "", `{"head":{"sha":"abc"}}`, 200},
		{"GET", "/api/7/repos/owner/repo/commits/abc/check-runs?per_page=100&page=1", "", `{"check_runs":[{"name":"test","status":"completed","conclusion":"failure","html_url":"https://github.com/owner/repo/actions/runs/77/job/91","head_sha":"abc"},{"name":"build","status":"in_progress","conclusion":null,"head_sha":"abc"}]}`, 200},
		{"GET", "/api/7/repos/owner/repo/commits/abc/statuses?per_page=100&page=1", "", `[{"context":"external","state":"success","target_url":"https://ci/test"},{"context":"external","state":"failure"}]`, 200},
	})
	defer done()
	b, err := c.command(context.Background(), []string{"pr", "checks", "12", "--json", "bucket,state,name,workflow,link"})
	if err != nil {
		t.Fatal(err)
	}
	var checks []map[string]any
	if json.Unmarshal(b, &checks) != nil {
		t.Fatal("invalid shape")
	}
	want := []map[string]any{
		{"name": "test", "bucket": "fail", "state": "FAILURE", "workflow": "", "link": "https://github.com/owner/repo/actions/runs/77/job/91", "headSha": "abc"},
		{"name": "build", "bucket": "pending", "state": "IN_PROGRESS", "workflow": "", "link": "", "headSha": "abc"},
		{"name": "external", "bucket": "pass", "state": "SUCCESS", "workflow": "", "link": "https://ci/test", "headSha": "abc"},
	}
	if !reflect.DeepEqual(checks, want) {
		t.Fatalf("checks %s", b)
	}
}

func TestChecksPagination(t *testing.T) {
	runs := make([]map[string]any, 100)
	statuses := make([]map[string]any, 100)
	for i := range runs {
		runs[i] = map[string]any{"name": "test", "status": "completed", "conclusion": "success", "head_sha": "abc"}
		statuses[i] = map[string]any{"context": "ci", "state": "success"}
	}
	c, done := fakeClient(t, []exchange{
		{"GET", "/api/7/repos/owner/repo/pulls/12", "", `{"head":{"sha":"abc"}}`, 200},
		{"GET", "/api/7/repos/owner/repo/commits/abc/check-runs?per_page=100&page=1", "", string(jsonBytes(map[string]any{"check_runs": runs})), 200},
		{"GET", "/api/7/repos/owner/repo/commits/abc/check-runs?per_page=100&page=2", "", `{"check_runs":[{"name":"late failure","status":"completed","conclusion":"failure","head_sha":"abc"}]}`, 200},
		{"GET", "/api/7/repos/owner/repo/commits/abc/statuses?per_page=100&page=1", "", string(jsonBytes(statuses)), 200},
		{"GET", "/api/7/repos/owner/repo/commits/abc/statuses?per_page=100&page=2", "", `[]`, 200},
	})
	defer done()
	b, err := c.checks(context.Background(), "12")
	if err != nil || !strings.Contains(string(b), "late failure") {
		t.Fatalf("pagination: %v", err)
	}
}

func TestThreadCommentsExactText(t *testing.T) {
	c, done := fakeClient(t, []exchange{{"POST", "/api/7/graphql", `{"query":"query($id:ID!,$cursor:String){node(id:$id){... on PullRequestReviewThread{comments(first:100,after:$cursor){nodes{databaseId} pageInfo{hasNextPage endCursor}}}}}","variables":{"id":"thread","cursor":null}}`, `{"data":{}}`, 200}})
	defer done()
	if _, err := c.GraphQL(context.Background(), GraphQLThreadComments, map[string]any{"id": "thread", "cursor": nil}); err != nil {
		t.Fatal(err)
	}
}

func TestRefusalsAndGraphQLErrors(t *testing.T) {
	const sentence = "This job's GitHub API door opens its own repository's pull requests only."
	c, done := fakeClient(t, []exchange{{"GET", "/api/7/repos/owner/repo/pulls/12", "", sentence, 403}})
	defer done()
	_, err := c.command(context.Background(), []string{"pr", "view", "12"})
	if err == nil || !strings.Contains(err.Error(), sentence) || !strings.Contains(err.Error(), "403") {
		t.Fatalf("lost refusal: %v", err)
	}
	c, done = fakeClient(t, []exchange{{"POST", "/api/7/graphql", `{"query":"q","variables":{}}`, `{"errors":[{"message":"not permitted job-seven-secret"}]}`, 200}})
	defer done()
	_, err = c.GraphQL(context.Background(), "q", map[string]any{})
	if err == nil || strings.Contains(err.Error(), fixture().Password) {
		t.Fatalf("GraphQL error: %v", err)
	}
}

func TestRedirectNeverSendsBearerToAnotherHost(t *testing.T) {
	c := NewClient(fixture())
	calls := 0
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "door:8787" {
			t.Error("credential left door")
		}
		rr := httptest.NewRecorder()
		rr.Header().Set("Location", "https://logs.other-host.test/download")
		rr.WriteHeader(302)
		res := rr.Result()
		res.Request = r
		return res, nil
	})
	_, err := c.request(context.Background(), "GET", c.repo("actions/jobs/91/logs"), nil)
	if calls != 1 || err == nil || !strings.Contains(err.Error(), "redirect refused") {
		t.Fatalf("redirect: calls=%d err=%v", calls, err)
	}
}

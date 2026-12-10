package gitaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// These texts are the CodeAF door's word-for-word allowlist, from
// internal/praf/github/graphql_ops.go. Do not reformat the query strings.
const (
	GraphQLMarkReady      = "mutation($id:ID!){markPullRequestReadyForReview(input:{pullRequestId:$id}){pullRequest{isDraft headRefOid}}}"
	GraphQLResolveThread  = "mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{id isResolved}}}"
	GraphQLThreadComments = `query($id:ID!,$cursor:String){node(id:$id){... on PullRequestReviewThread{comments(first:100,after:$cursor){nodes{databaseId} pageInfo{hasNextPage endCursor}}}}}`
)

type Client struct {
	access *Access
	http   *http.Client
}

func NewClient(a *Access) *Client {
	return &Client{access: a, http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (c *Client) request(ctx context.Context, method, path string, body any) ([]byte, error) {
	var b []byte
	if body != nil {
		var err error
		b, err = json.Marshal(body)
		if err != nil {
			return nil, errors.New("GitHub door: invalid request body")
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.access.APIURL+"/"+path, bytes.NewReader(b))
	if err != nil {
		return nil, errors.New("GitHub door: invalid request")
	}
	req.Header.Set("Authorization", "Bearer "+c.access.Password)
	req.Header.Set("Accept", "application/vnd.github+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GitHub door request failed: %s", strings.ReplaceAll(err.Error(), c.access.Password, "[redacted]"))
	}
	defer res.Body.Close()
	b, err = io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return nil, errors.New("GitHub door: could not read response")
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		message := strings.TrimSpace(string(b))
		if len(message) > 2000 {
			message = message[:2000]
		}
		if res.StatusCode >= 300 && res.StatusCode < 400 {
			message = "redirect refused; job access cannot leave the GitHub door"
		}
		return nil, fmt.Errorf("GitHub door: HTTP %d: %s", res.StatusCode, strings.ReplaceAll(message, c.access.Password, "[redacted]"))
	}
	return b, nil
}
func (c *Client) repo(path string) string { return "repos/" + c.access.Repo + "/" + path }
func (c *Client) get(ctx context.Context, path string, out any) error {
	b, err := c.request(ctx, "GET", c.repo(path), nil)
	if err != nil {
		return err
	}
	if json.Unmarshal(b, out) != nil {
		return errors.New("GitHub door: invalid JSON response")
	}
	return nil
}
func (c *Client) GraphQL(ctx context.Context, query string, variables map[string]any) ([]byte, error) {
	b, err := c.request(ctx, "POST", "graphql", map[string]any{"query": query, "variables": variables})
	if err != nil {
		return nil, err
	}
	var envelope struct{ Errors []struct{ Message string } }
	if json.Unmarshal(b, &envelope) != nil {
		return nil, errors.New("GitHub door: invalid GraphQL response")
	}
	if len(envelope.Errors) > 0 {
		return nil, fmt.Errorf("GitHub door GraphQL: %s", strings.ReplaceAll(envelope.Errors[0].Message, c.access.Password, "[redacted]"))
	}
	return b, nil
}

// Result is the stdout/stderr contract the existing gh callers consume.
type Result struct {
	Stdout, Stderr string
	ExitCode       int
}

func Command(ctx context.Context, args ...string) Result {
	c := NewClient(From(ctx))
	out, err := c.command(ctx, args)
	if err != nil {
		return Result{Stderr: Redact(ctx, err.Error()), ExitCode: 1}
	}
	return Result{Stdout: Redact(ctx, string(out))}
}
func flag(args []string, name string) string {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}
func jsonBytes(v any) []byte { b, _ := json.Marshal(v); return b }
func (c *Client) command(ctx context.Context, args []string) ([]byte, error) {
	if len(args) < 2 {
		return nil, errors.New("GitHub door: unsupported gh operation")
	}
	if args[0] == "api" {
		fields := map[string]any{}
		for i, a := range args {
			if (a == "-f" || a == "-F") && i+1 < len(args) {
				k, v, _ := strings.Cut(args[i+1], "=")
				if k == "body" {
					v = strings.ReplaceAll(v, c.access.Password, "[redacted]")
				}
				fields[k] = v
			}
		}
		if args[1] == "graphql" {
			query, _ := fields["query"].(string)
			if query != GraphQLResolveThread && query != "mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{isResolved}}}" {
				return nil, errors.New("GitHub door: unsupported GraphQL operation")
			}
			id, _ := fields["id"].(string)
			return c.GraphQL(ctx, GraphQLResolveThread, map[string]any{"id": id})
		}
		path := ""
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "repos/") {
				path = a
				break
			}
		}
		path = strings.ReplaceAll(path, ":owner/:repo", c.access.Repo)
		if !strings.HasPrefix(path, "repos/"+c.access.Repo+"/pulls/") || flag(args, "-X") != "POST" || !strings.HasSuffix(path, "/replies") {
			return nil, errors.New("GitHub door: unsupported REST operation")
		}
		return c.request(ctx, "POST", path, fields)
	}
	if args[0] == "run" && args[1] == "view" && len(args) > 2 {
		return c.failedLogs(ctx, args[2])
	}
	if args[0] != "pr" {
		return nil, errors.New("GitHub door: unsupported gh operation")
	}
	switch args[1] {
	case "create":
		body := map[string]any{"base": flag(args, "--base"), "head": flag(args, "--head"), "title": strings.ReplaceAll(flag(args, "--title"), c.access.Password, "[redacted]"), "body": strings.ReplaceAll(flag(args, "--body"), c.access.Password, "[redacted]")}
		b, err := c.request(ctx, "POST", c.repo("pulls"), body)
		if err != nil {
			return nil, err
		}
		var pr struct {
			URL string `json:"html_url"`
		}
		if json.Unmarshal(b, &pr) != nil || pr.URL == "" {
			return nil, errors.New("GitHub door: create PR returned no html_url")
		}
		return []byte(pr.URL + "\n"), nil
	case "view":
		if len(args) < 3 {
			break
		}
		var pr struct{ Body string }
		if err := c.get(ctx, "pulls/"+url.PathEscape(args[2]), &pr); err != nil {
			return nil, err
		}
		return []byte(pr.Body), nil
	case "edit":
		if len(args) < 3 {
			break
		}
		_, err := c.request(ctx, "PATCH", c.repo("pulls/"+url.PathEscape(args[2])), map[string]any{"body": strings.ReplaceAll(flag(args, "--body"), c.access.Password, "[redacted]")})
		return nil, err
	case "checks":
		if len(args) < 3 {
			break
		}
		return c.checks(ctx, args[2])
	case "ready":
		if len(args) < 3 {
			break
		}
		var pr struct {
			ID string `json:"node_id"`
		}
		if err := c.get(ctx, "pulls/"+url.PathEscape(args[2]), &pr); err != nil {
			return nil, err
		}
		return c.GraphQL(ctx, GraphQLMarkReady, map[string]any{"id": pr.ID})
	}
	return nil, errors.New("GitHub door: unsupported gh operation")
}

func bucket(state string) string {
	switch strings.ToLower(state) {
	case "success":
		return "pass"
	case "neutral", "skipped":
		return "skipping"
	case "cancelled":
		return "cancel"
	case "failure", "timed_out", "action_required", "startup_failure", "stale", "error":
		return "fail"
	default:
		return "pending"
	}
}
func (c *Client) checks(ctx context.Context, number string) ([]byte, error) {
	var pr struct{ Head struct{ SHA string } }
	if err := c.get(ctx, "pulls/"+url.PathEscape(number), &pr); err != nil {
		return nil, err
	}
	if pr.Head.SHA == "" {
		return nil, errors.New("GitHub door: PR has no head SHA")
	}
	checks := []map[string]any{}
	for page := 1; ; page++ {
		var res struct {
			Runs []struct {
				Name, Status, Conclusion string
				URL                      string `json:"html_url"`
				SHA                      string `json:"head_sha"`
			} `json:"check_runs"`
		}
		if err := c.get(ctx, fmt.Sprintf("commits/%s/check-runs?per_page=100&page=%d", url.PathEscape(pr.Head.SHA), page), &res); err != nil {
			return nil, err
		}
		for _, r := range res.Runs {
			state := r.Conclusion
			if r.Status != "completed" {
				state = r.Status
			}
			checks = append(checks, map[string]any{"bucket": bucket(state), "state": strings.ToUpper(state), "name": r.Name, "workflow": "", "link": r.URL, "headSha": r.SHA})
		}
		if len(res.Runs) < 100 {
			break
		}
	}
	// The statuses endpoint is newest first. Retain only the newest per context.
	seen := map[string]bool{}
	for page := 1; ; page++ {
		var statuses []struct {
			Context, State string
			URL            string `json:"target_url"`
		}
		if err := c.get(ctx, fmt.Sprintf("commits/%s/statuses?per_page=100&page=%d", url.PathEscape(pr.Head.SHA), page), &statuses); err != nil {
			return nil, err
		}
		for _, s := range statuses {
			if seen[s.Context] {
				continue
			}
			seen[s.Context] = true
			checks = append(checks, map[string]any{"bucket": bucket(s.State), "state": strings.ToUpper(s.State), "name": s.Context, "workflow": "", "link": s.URL, "headSha": pr.Head.SHA})
		}
		if len(statuses) < 100 {
			break
		}
	}
	return jsonBytes(checks), nil
}

func (c *Client) failedLogs(ctx context.Context, runID string) ([]byte, error) {
	if _, err := strconv.ParseUint(runID, 10, 64); err != nil {
		return nil, errors.New("GitHub door: invalid Actions run id")
	}
	var out bytes.Buffer
	for page := 1; ; page++ {
		var res struct {
			Jobs []struct {
				ID               int64
				Name, Conclusion string
			}
		}
		if err := c.get(ctx, fmt.Sprintf("actions/runs/%s/jobs?per_page=100&page=%d", runID, page), &res); err != nil {
			return nil, err
		}
		for _, j := range res.Jobs {
			if bucket(j.Conclusion) != "fail" && bucket(j.Conclusion) != "cancel" {
				continue
			}
			b, err := c.request(ctx, "GET", c.repo(fmt.Sprintf("actions/jobs/%d/logs", j.ID)), nil)
			if err != nil {
				return nil, fmt.Errorf("failed Actions logs: %w", err)
			}
			fmt.Fprintf(&out, "%s\n%s\n", j.Name, b)
		}
		if len(res.Jobs) < 100 {
			break
		}
	}
	return out.Bytes(), nil
}

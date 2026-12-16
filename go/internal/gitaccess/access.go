// Package gitaccess holds a job's doors in memory, scoped to its execution.
// Access must never be forwarded in reasoner kwargs, notes or git arguments.
package gitaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Agent-Field/agentfield/sdk/go/agent"
)

type Access struct {
	GitURL   string `json:"git_url"`
	APIURL   string `json:"api_url"`
	Username string `json:"username"`
	Password string `json:"password"`
	Repo     string `json:"repo"`
	// AuthorName and AuthorEmail, when both are set, author and commit the
	// run's git commits as the person who started the job instead of the
	// container's identity. Both are cleared together when either is invalid:
	// a bad identity falls back to the container's, it never fails the run.
	AuthorName  string `json:"author_name,omitempty"`
	AuthorEmail string `json:"author_email,omitempty"`
}

// String prevents accidental formatting of the credential.
func (a Access) String() string { return "[job git_access]" }

type contextKey struct{}

var scopes sync.Map

// Retain only mode markers after cleanup, never credentials. A queued child
// starting after cancellation must fail, rather than inherit a shared token.
// Explicit access on a later factory step may reopen the same execution scope.
// Each marker holds the time its run ended; markers older than endedScopeKeep
// are dropped when another run ends, so a long-lived node does not grow. The
// window is far longer than any execution can stay queued, so a late child of
// an ended run still fails closed rather than falling back to standalone mode.
var endedScopes sync.Map

const endedScopeKeep = 7 * 24 * time.Hour

// nowFn is a seam for tests, which replace it without running in parallel.
var nowFn = time.Now

func markEnded(id string) {
	now := nowFn()
	endedScopes.Range(func(k, v any) bool {
		if at, ok := v.(time.Time); ok && now.Sub(at) > endedScopeKeep {
			endedScopes.CompareAndDelete(k, v)
		}
		return true
	})
	endedScopes.Store(id, now)
}

var executionContextFrom = agent.ExecutionContextFrom

func scope(ctx context.Context) string {
	ec := executionContextFrom(ctx)
	if ec.RunID != "" {
		return ec.RunID
	}
	return ec.RootWorkflowID
}

func With(ctx context.Context, a *Access) context.Context {
	return context.WithValue(ctx, contextKey{}, a)
}
func From(ctx context.Context) *Access {
	if a, ok := ctx.Value(contextKey{}).(*Access); ok {
		return a
	}
	if id := scope(ctx); id != "" {
		if a, ok := scopes.Load(id); ok {
			return a.(*Access)
		}
	}
	return nil
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func Parse(raw any, repoURL string) (*Access, error) {
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, errors.New("git_access must be an object")
	}
	var a Access
	if string(data) == "null" || json.Unmarshal(data, &a) != nil {
		return nil, errors.New("git_access must be an object with string fields")
	}
	for _, f := range []struct{ name, value string }{{"git_url", a.GitURL}, {"api_url", a.APIURL}, {"username", a.Username}, {"password", a.Password}, {"repo", a.Repo}} {
		if strings.TrimSpace(f.value) == "" || strings.ContainsAny(f.value, "\x00\r\n") {
			return nil, fmt.Errorf("git_access: invalid or missing %s", f.name)
		}
	}
	for _, f := range []struct{ name, value string }{{"git_url", a.GitURL}, {"api_url", a.APIURL}} {
		u, e := url.Parse(f.value)
		if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(f.value, "\"\\ ") {
			return nil, fmt.Errorf("git_access: %s must be an http or https URL without credentials, query or fragment", f.name)
		}
	}
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !repoPattern.MatchString(a.Repo) || !strings.EqualFold(strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git"), a.Repo) {
		return nil, errors.New("git_access: repo must match the run's https://github.com/owner/name repository URL")
	}
	a.GitURL = strings.TrimRight(a.GitURL, "/") + "/"
	a.APIURL = strings.TrimRight(a.APIURL, "/")
	a.AuthorName, a.AuthorEmail = strings.TrimSpace(a.AuthorName), strings.TrimSpace(a.AuthorEmail)
	if a.AuthorName != "" || a.AuthorEmail != "" {
		if !validIdentity(a.AuthorName) || !validIdentity(a.AuthorEmail) || !strings.Contains(a.AuthorEmail, "@") {
			a.AuthorName, a.AuthorEmail = "", ""
		}
	}
	return &a, nil
}

const identityMaxLen = 200

// validIdentity reports whether one author field can go into a git identity.
// Parse calls it only when the pair is present, so empty is invalid here.
func validIdentity(s string) bool {
	return s != "" && len(s) <= identityMaxLen && !strings.ContainsAny(s, "\x00\r\n")
}

// Enter validates before work starts and removes the access from the handler's
// input. Descendants recover it from the execution scope, never from app.Call.
// The owning handler must defer cleanup, including on failure.
func Enter(ctx context.Context, input map[string]any) (context.Context, map[string]any, func(), error) {
	raw, present := input["git_access"]
	if !present {
		if id := scope(ctx); id != "" {
			if _, ended := endedScopes.Load(id); ended && From(ctx) == nil {
				return ctx, nil, func() {}, errors.New("git_access: this run's job doors have been cleared")
			}
		}
		if a := From(ctx); a != nil {
			if err := localExecutorOnly(input); err != nil {
				return ctx, nil, func() {}, err
			}
			// Keep the owning invocation's access on this handler's context even
			// if the parent is cancelled while this child is still completing.
			ctx = With(ctx, a)
		}
		return ctx, input, func() {}, nil
	}
	if err := localExecutorOnly(input); err != nil {
		return ctx, nil, func() {}, err
	}
	repoURL, _ := input["repo_url"].(string)
	if cfg, ok := input["config"].(map[string]any); ok {
		if repoURL == "" {
			repoURL, _ = cfg["repo_url"].(string)
		}
		if rawRepos, ok := cfg["repos"]; ok {
			b, err := json.Marshal(rawRepos)
			var repos []struct {
				RepoURL string `json:"repo_url"`
			}
			if err != nil || json.Unmarshal(b, &repos) != nil || len(repos) > 1 {
				return ctx, nil, func() {}, errors.New("git_access supports the job's single repository only")
			}
			if len(repos) == 1 {
				if repoURL == "" {
					repoURL = repos[0].RepoURL
				} else if repos[0].RepoURL != "" && strings.TrimSuffix(repoURL, ".git") != strings.TrimSuffix(repos[0].RepoURL, ".git") {
					return ctx, nil, func() {}, errors.New("git_access: conflicting run repository URLs")
				}
			}
		}
	}
	if repoURL == "" {
		if path, _ := input["repo_path"].(string); path != "" {
			cmd := exec.CommandContext(ctx, "git", "config", "--get", "remote.origin.url")
			cmd.Dir = path
			cmd.Env = StripTokens(os.Environ())
			b, _ := cmd.Output()
			repoURL = strings.TrimSpace(string(b))
		}
	}
	a, err := Parse(raw, repoURL)
	if err != nil {
		return ctx, nil, func() {}, err
	}
	if scope(ctx) == "" {
		return ctx, nil, func() {}, errors.New("git_access requires an execution run ID or root workflow ID to scope child reasoners")
	}
	clean := make(map[string]any, len(input)-1)
	for k, v := range input {
		if k != "git_access" {
			clean[k] = v
		}
	}
	cleanup := func() {}
	if id := scope(ctx); id != "" {
		if old, loaded := scopes.LoadOrStore(id, a); loaded {
			if *old.(*Access) != *a {
				return ctx, nil, cleanup, errors.New("git_access conflicts with the active run's doors")
			}
		} else {
			cleanup = func() { markEnded(id); scopes.CompareAndDelete(id, a) }
		}
		endedScopes.Delete(id)
	}
	return With(ctx, a), clean, cleanup, nil
}

func localExecutorOnly(input map[string]any) error {
	target, _ := input["execute_fn_target"].(string)
	if cfg, ok := input["config"].(map[string]any); ok && target == "" {
		target, _ = cfg["execute_fn_target"].(string)
	}
	if target != "" {
		return errors.New("git_access: external execute_fn_target cannot use this node's in-memory job doors; use the built-in executor")
	}
	return nil
}

func StripTokens(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		if k != "GH_TOKEN" && k != "GITHUB_TOKEN" {
			out = append(out, e)
		}
	}
	return out
}

type pushKey struct{}

// WithPush marks work that must fetch and push through the job's git door
// itself: the CI fixer and PR resolver agents. Everything else runs Sealed.
func WithPush(ctx context.Context) context.Context {
	return context.WithValue(ctx, pushKey{}, true)
}

// CanPush says whether WithPush marked this work.
func CanPush(ctx context.Context) bool {
	v, _ := ctx.Value(pushKey{}).(bool)
	return v
}

// Environment returns the original slice unchanged outside door mode. In door
// mode it routes github.com through the job's git door and answers git's
// credential request for that door only.
func Environment(ctx context.Context, env []string) []string {
	return environment(ctx, env, true)
}

// Sealed is Environment without the job's credential, for processes that never
// talk to GitHub: the repository's own build, test and criteria commands, and
// agents that do not push. Shared tokens are still removed, github.com still
// points at the door and no helper answers, so a stray git call fails closed.
// Outside door mode it returns the original slice unchanged.
func Sealed(ctx context.Context, env []string) []string {
	return environment(ctx, env, false)
}

func environment(ctx context.Context, env []string, credential bool) []string {
	a := From(ctx)
	if a == nil {
		return env
	}
	m := map[string]string{}
	keys := []string{}
	for _, e := range StripTokens(env) {
		k, v, ok := strings.Cut(e, "=")
		if ok && strings.HasPrefix(k, "SWE_GIT_") && k != "SWE_GIT_HARNESS_BINARY" {
			continue
		}
		if ok {
			if _, exists := m[k]; !exists {
				keys = append(keys, k)
			}
			m[k] = v
		}
	}
	put := func(k, v string) {
		if _, ok := m[k]; !ok {
			keys = append(keys, k)
		}
		m[k] = v
	}
	n, _ := strconv.Atoi(m["GIT_CONFIG_COUNT"])
	if n < 0 {
		n = 0
	}
	u, _ := url.Parse(a.GitURL)
	// Reset existing helpers and headers: a container's shared credentials must
	// never authenticate this job. The helper only answers for this door/path.
	helper := `!f() { test "$1" = get || exit 0; protocol= host= path=; while IFS= read -r line; do case "$line" in protocol=*) protocol=${line#protocol=};; host=*) host=${line#host=};; path=*) path=${line#path=};; esac; done; test "$protocol://$host/" = "$SWE_GIT_ORIGIN" || exit 0; case "$path" in "$SWE_GIT_PATH"*) printf 'username=%s\npassword=%s\n' "$SWE_GIT_USERNAME" "$SWE_GIT_PASSWORD";; esac; }; f`
	settings := [][2]string{{"url." + a.GitURL + ".insteadOf", "https://github.com/"}, {"credential.helper", ""}}
	if credential {
		settings = append(settings, [2]string{"credential.helper", helper})
	}
	settings = append(settings, [2]string{"credential.useHttpPath", "true"}, [2]string{"http.extraHeader", ""}, [2]string{"http.followRedirects", "false"})
	for _, s := range settings {
		put(fmt.Sprintf("GIT_CONFIG_KEY_%d", n), s[0])
		put(fmt.Sprintf("GIT_CONFIG_VALUE_%d", n), s[1])
		n++
	}
	put("GIT_CONFIG_COUNT", strconv.Itoa(n))
	put("GIT_TERMINAL_PROMPT", "0")
	// The job person's identity replaces the container's (an image ENV such as
	// GIT_AUTHOR_NAME="SWE-AF" included): git reads these before user.name.
	if a.AuthorName != "" && a.AuthorEmail != "" {
		put("GIT_AUTHOR_NAME", a.AuthorName)
		put("GIT_AUTHOR_EMAIL", a.AuthorEmail)
		put("GIT_COMMITTER_NAME", a.AuthorName)
		put("GIT_COMMITTER_EMAIL", a.AuthorEmail)
	}
	if credential {
		put("SWE_GIT_ORIGIN", u.Scheme+"://"+u.Host+"/")
		put("SWE_GIT_PATH", strings.TrimPrefix(u.Path, "/"))
		put("SWE_GIT_USERNAME", a.Username)
		put("SWE_GIT_PASSWORD", a.Password)
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

func Redact(ctx context.Context, s string) string {
	if a := From(ctx); a != nil && a.Password != "" {
		s = strings.ReplaceAll(s, a.Password, "[redacted]")
	}
	return s
}

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Agent-Field/agentfield/sdk/go/agent"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Agent-Field/SWE-AF/go/internal/gitaccess"
)

func TestEveryPipelineReasonerDeclaresGitAccessObject(t *testing.T) {
	t.Setenv("SWE_PRO_ENGINE", "0")
	for _, fast := range []bool{false, true} {
		n, err := BuildAgent("test-doors", "8005", "test")
		if err != nil {
			t.Fatal(err)
		}
		if fast {
			n.RegisterFast()
		} else {
			n.RegisterPlanner()
		}
		for name, m := range n.RegisteredMeta() {
			if name == "get_workspace_handle" {
				continue
			}
			var s struct {
				Properties map[string]map[string]any
			}
			if json.Unmarshal(m.InputSchema, &s) != nil || s.Properties["git_access"]["type"] != "object" {
				t.Errorf("%s does not declare git_access as an object", name)
			}
		}
	}
}

func TestProSidecarRefusesDoorsInsteadOfUsingSharedAccess(t *testing.T) {
	n, err := BuildAgent("test", "8005", "test")
	if err != nil {
		t.Fatal(err)
	}
	regHandler(n, "pro_execute", &struct{}{}, func(context.Context, *struct{}, map[string]any) (any, error) {
		t.Fatal("pro sidecar dispatched")
		return nil, nil
	})
	_, err = n.App.Execute(gitaccess.With(context.Background(), &gitaccess.Access{}), "pro_execute", map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "in-memory job doors") {
		t.Fatalf("unclear sidecar refusal: %v", err)
	}
}

func TestConcurrentReasonerHTTPCallsRecoverOnlyTheirRunsDoors(t *testing.T) {
	n, err := BuildAgent("test", "8005", "test")
	if err != nil {
		t.Fatal(err)
	}
	var ready sync.WaitGroup
	ready.Add(2)
	regHandler(n, "child", &struct{}{}, func(ctx context.Context, _ *struct{}, input map[string]any) (any, error) {
		if _, present := input["git_access"]; present {
			t.Error("child received serialized access")
		}
		a := gitaccess.From(ctx)
		id := agent.ExecutionContextFrom(ctx).RunID
		if a == nil || a.Password != id {
			t.Error("child received wrong run's doors")
		}
		return map[string]any{"success": true}, nil
	})
	regHandler(n, "parent", &struct{}{}, func(ctx context.Context, _ *struct{}, input map[string]any) (any, error) {
		ready.Done()
		ready.Wait()
		if _, present := input["git_access"]; present {
			t.Error("handler received serializable access")
		}
		request := httptest.NewRequest("POST", "/reasoners/child", strings.NewReader(`{}`))
		request.Header.Set("X-Run-ID", agent.ExecutionContextFrom(ctx).RunID)
		reply := httptest.NewRecorder()
		n.App.ServeHTTP(reply, request)
		if reply.Code != 200 {
			t.Errorf("child HTTP status: %d", reply.Code)
		}
		return map[string]any{"success": true}, nil
	})
	var wg sync.WaitGroup
	for _, id := range []string{"job-one", "job-two"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			body := fmt.Sprintf(`{"repo_url":"https://github.com/o/r","git_access":{"git_url":"http://door/git/%s/github.com/","api_url":"http://door/api/%s","username":"x-access-token","password":"%s","repo":"o/r"}}`, id, id, id)
			r := httptest.NewRequest("POST", "/reasoners/parent", strings.NewReader(body))
			r.Header.Set("X-Run-ID", id)
			reply := httptest.NewRecorder()
			n.App.ServeHTTP(reply, r)
			if reply.Code != 200 {
				t.Errorf("parent HTTP status: %d", reply.Code)
			}
		}(id)
	}
	wg.Wait()
}

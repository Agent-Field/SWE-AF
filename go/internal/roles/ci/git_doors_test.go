package ci

import (
	"context"
	"strings"
	"testing"

	"github.com/Agent-Field/SWE-AF/go/internal/gitaccess"
	"github.com/Agent-Field/SWE-AF/go/internal/prompts/advisor"
)

func TestResolverDoorPromptAndStandaloneGolden(t *testing.T) {
	if got := resolverSystemPrompt(context.Background()); got != advisor.PRResolverSystemPrompt {
		t.Fatal("standalone prompt changed")
	}
	ctx := gitaccess.With(context.Background(), &gitaccess.Access{})
	got := resolverSystemPrompt(ctx)
	if strings.Contains(got, "gh run view") || strings.Contains(got, "GH_TOKEN") || !strings.Contains(got, "Use plain git") || !strings.Contains(got, "orchestrator through this job's door") {
		t.Fatal("resolver prompt did not switch to doors")
	}
}

func TestDoorCIFixerPromptsHaveNoGHInstructions(t *testing.T) {
	ctx := gitaccess.With(context.Background(), &gitaccess.Access{})
	for _, text := range []string{
		advisor.CIFixerSystemPrompt,
		advisor.PRResolverSystemPrompt,
		"(No log captured. Run `gh run view <run-id> --log-failed` to fetch it.)",
		advisor.CIFixerTaskPrompt(advisor.CIFixerTaskOptions{}),
	} {
		if doorCIPrompt(context.Background(), text) != text {
			t.Fatal("standalone prompt changed")
		}
		if got := doorCIPrompt(ctx, text); strings.Contains(got, "gh run view") || strings.Contains(got, "gh pr checks") {
			t.Fatal("door CI prompt still tells the agent to run gh")
		}
	}
}

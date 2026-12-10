package harnessx

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Agent-Field/agentfield/sdk/go/harness"

	"github.com/Agent-Field/SWE-AF/go/internal/gitaccess"
)

// doorHarness applies environment only to this invocation. The tiny launcher
// is needed because the pinned SDK's CodeAF runner preserves empty env values.
// It contains no credential; the real agent starts with both tokens absent.
func doorHarness(ctx context.Context, opts harness.Options) (harness.Options, func(), error) {
	if gitaccess.From(ctx) == nil {
		return opts, func() {}, nil
	}
	base := os.Environ()
	for k, v := range opts.Env {
		base = append(base, k+"="+v)
	}
	// Only work marked WithPush (the CI fixer and PR resolver) receives the
	// job's credential; every other agent runs sealed and cannot use the door.
	environment := gitaccess.Sealed
	if gitaccess.CanPush(ctx) {
		environment = gitaccess.Environment
	}
	env := map[string]string{}
	for _, e := range environment(ctx, base) {
		k, v, _ := strings.Cut(e, "=")
		env[k] = v
	}
	// Empty overlays also remove inherited tokens on the SDK's legacy runners.
	env["GH_TOKEN"] = ""
	env["GITHUB_TOKEN"] = ""
	real := opts.BinPath
	pinned := real != ""
	if real == "" {
		provider := opts.Provider
		if provider == "" {
			provider = harness.ProviderCodeAF
		}
		// Static SDK discovery honors managed installations and binary pins.
		// Probe=false does no subprocess execution or downloading. Authentication
		// health is irrelevant here; the actual harness validates its model key.
		reports, err := harness.Doctor(ctx, harness.DoctorOptions{Providers: []string{provider}, Probe: false})
		if err != nil || len(reports) != 1 || !reports[0].Installed {
			return opts, func() {}, fmt.Errorf("git_access: harness executable unavailable for provider %q", provider)
		}
		real = reports[0].Binary
	}
	real, err := exec.LookPath(real)
	if err != nil {
		return opts, func() {}, fmt.Errorf("git_access: harness executable unavailable")
	}
	dir, err := os.MkdirTemp("", "swe-git-launcher-")
	if err != nil {
		return opts, func() {}, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	launcher := filepath.Join(dir, filepath.Base(real))
	if err = os.WriteFile(launcher, []byte("#!/bin/sh\nunset GH_TOKEN GITHUB_TOKEN\nexec \"$SWE_GIT_HARNESS_BINARY\" \"$@\"\n"), 0700); err != nil {
		cleanup()
		return opts, func() {}, err
	}
	env["SWE_GIT_HARNESS_BINARY"] = real
	opts.Env = env
	opts.BinPath = launcher
	// A custom BinPath pins the legacy aforge protocol unless named codeaf.
	if opts.Provider == "aforge" && !pinned && os.Getenv("AFORGE_BIN") == "" && !strings.HasPrefix(filepath.Base(real), "aforge") {
		opts.Provider = harness.ProviderCodeAF
	}
	return opts, cleanup, nil
}

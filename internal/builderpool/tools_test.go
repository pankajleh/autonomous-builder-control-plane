package builderpool

import (
	"testing"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
)

// The live case (2026-11-29): Playwright has three browser folders, so ToolVersions answers three playwright entries.
// Compared by name alone, only the last one could ever match, and every builder was refused.
func TestDifferentToolComparesEachNameAndVersion(t *testing.T) {
	live := []builderproto.Tool{
		{Name: "claude", Version: "2.1.331 (Claude Code)"},
		{Name: "codex", Version: "codex-cli 0.171.0"},
		{Name: "git", Version: "git version 2.43.0"},
		{Name: "node", Version: "v22.11.0"},
		{Name: "node", Version: "v24.19.0"},
		{Name: "playwright", Version: "chromium-1234"},
		{Name: "playwright", Version: "chromium_headless_shell-1234"},
		{Name: "playwright", Version: "ffmpeg-1011"},
		{Name: "pnpm-store", Version: "v10"},
	}
	reversed := make([]builderproto.Tool, len(live))
	for i := range live {
		reversed[len(live)-1-i] = live[i]
	}
	if got := differentTool(live, live); got != "" {
		t.Fatalf("the same tools differ: %q", got)
	}
	if got := differentTool(reversed, live); got != "" {
		t.Fatalf("the same tools in another order differ: %q", got)
	}

	missing := append([]builderproto.Tool{}, live[:6]...)
	missing = append(missing, live[7:]...) // no chromium_headless_shell
	if got := differentTool(missing, live); got != "playwright chromium_headless_shell-1234" {
		t.Fatalf("a missing browser folder: %q", got)
	}

	other := append([]builderproto.Tool{}, live...)
	other[4] = builderproto.Tool{Name: "node", Version: "v24.20.0"}
	if got := differentTool(other, live); got != "node v24.19.0" {
		t.Fatalf("another Node version: %q", got)
	}

	extra := append(append([]builderproto.Tool{}, live...), builderproto.Tool{Name: "playwright", Version: "firefox-1490"})
	if got := differentTool(extra, live); got != "10 tools, serve has 9" {
		t.Fatalf("an extra browser folder: %q", got)
	}

	twice := append(append([]builderproto.Tool{}, live[:8]...), live[5]) // chromium twice instead of pnpm-store
	if got := differentTool(twice, live); got != "pnpm-store v10" {
		t.Fatalf("a folder counted twice in place of another: %q", got)
	}
}

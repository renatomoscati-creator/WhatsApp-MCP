package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vukappa4/whatsapp-mcp/internal/claudecode"
	"github.com/vukappa4/whatsapp-mcp/internal/config"
	"github.com/vukappa4/whatsapp-mcp/internal/hooks"
)

// install re-registers the hooks in every recorded Claude config folder
// whose settings carry an older gate or are gone, drops a recorded folder
// that no longer exists, leaves a current one as it is and only warns about the
// folder it runs under when that one is not recorded.
func TestSyncClaudeSettings(t *testing.T) {
	dir := t.TempDir()
	tempAppDir(t, dir)
	cfg, err := config.New(config.ProfileDev, "")
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "bin-dev", exeName)
	name := mcpServerName(cfg.Profile)
	stale, current, gone := filepath.Join(dir, "stale"), filepath.Join(dir, "current"), filepath.Join(dir, "gone")
	emptied := filepath.Join(dir, "emptied")
	if err := os.MkdirAll(emptied, 0o700); err != nil {
		t.Fatal(err)
	}
	other, unrecorded := filepath.Join(dir, "other"), filepath.Join(dir, "unrecorded")
	register := func(d, server, matcher string) string {
		t.Helper()
		file := filepath.Join(d, "settings.json")
		if err := claudecode.Register(file, exe, server); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(file)
		if err := os.WriteFile(file, []byte(strings.Replace(string(b), hooks.PreToolMatcher, matcher, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	staleFile := register(stale, name, hooks.FirstPreToolMatcher)
	currentFile := register(current, name, hooks.PreToolMatcher)
	otherFile := register(other, mcpServerName(config.ProfileProd), hooks.FirstPreToolMatcher)
	unrecordedFile := register(unrecorded, name, hooks.FirstPreToolMatcher)
	for _, d := range []string{stale, current, gone, emptied} {
		if err := config.RecordClaudeDir(cfg.DataDir, d); err != nil {
			t.Fatal(err)
		}
	}
	// A folder that registers only another profile is checked, never
	// adopted or rewritten.
	t.Setenv("CLAUDE_CONFIG_DIR", other)
	currentBefore, _ := os.ReadFile(currentFile)
	var out bytes.Buffer
	syncClaudeSettings(cfg, exe, &out)
	if why := claudecode.GateProblem(staleFile); why != "" {
		t.Errorf("stale settings not updated: %s\n%s", why, out.String())
	}
	if after, _ := os.ReadFile(currentFile); string(after) != string(currentBefore) {
		t.Error("current settings rewritten")
	}
	if why := claudecode.GateProblem(otherFile); why == "" {
		t.Error("settings of a folder not recorded rewritten")
	}
	if why := claudecode.GateProblem(filepath.Join(emptied, "settings.json")); why != "" {
		t.Errorf("a recorded folder whose settings.json is gone not registered again: %s\n%s", why, out.String())
	}
	dirs, err := config.LoadClaudeDirs(cfg.DataDir)
	if err != nil || len(dirs) != 3 || !config.SameDir(dirs[0], stale) || !config.SameDir(dirs[1], current) || !config.SameDir(dirs[2], emptied) {
		t.Errorf("record after sync: %v %v", dirs, err)
	}
	for _, want := range []string{
		"Claude Code settings " + staleFile + " updated to this version",
		"Claude config folder " + gone + " no longer exists: dropped from the record.",
		"Claude Code settings " + filepath.Join(emptied, "settings.json") + " updated to this version",
		"Claude Code settings in " + other + " are older than this version: run `whatsapp-mcp setup-claude --profile dev`",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), current) {
		t.Errorf("output names the current folder:\n%s", out.String())
	}

	// A folder that registers this profile with the program the hooks run
	// joins the record and is brought up to date.
	t.Setenv("CLAUDE_CONFIG_DIR", unrecorded)
	out.Reset()
	syncClaudeSettings(cfg, exe, &out)
	if why := claudecode.GateProblem(unrecordedFile); why != "" {
		t.Errorf("adopted settings not updated: %s\n%s", why, out.String())
	}
	dirs, err = config.LoadClaudeDirs(cfg.DataDir)
	if err != nil || len(dirs) != 4 || !config.SameDir(dirs[3], unrecorded) {
		t.Errorf("record after adoption: %v %v", dirs, err)
	}
	if want := "Claude config folder " + unrecorded + " registers this profile: recorded"; !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
}

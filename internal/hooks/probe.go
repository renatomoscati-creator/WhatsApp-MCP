package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// probeTool is a tool no server has: a gate that checks every tool but the
// read tools asks for it, an older gate lets it pass.
const probeTool = "mcp__whatsapp__whatsapp_gate_probe"

// probeTimeout bounds one run of the probed hook.
const probeTimeout = 10 * time.Second

// ProbeGate runs exe as Claude Code runs the PreToolUse gate, on a tool
// none of ReadTools names, and reports an error unless it asks or denies:
// a binary older than this gate lets every tool it does not know pass. The
// probe has no session, so the gate decides from the tool alone and writes
// nothing.
func ProbeGate(exe string) error {
	in, err := json.Marshal(map[string]any{"session_id": "gate-probe", "hook_event_name": "PreToolUse",
		"tool_name": probeTool, "tool_input": map[string]any{}, "permission_mode": "default"})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "hook", "pre-tool")
	cmd.Stdin = bytes.NewReader(in)
	// Outside a scheduled run: the gate asks rather than looks up a run.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "CLAUDE_CODE_HOST_SCHEDULED_RUN=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%s hook pre-tool: %w", exe, err)
	}
	var d preToolOutput
	if json.Unmarshal(out, &d) == nil {
		switch d.HookSpecificOutput.PermissionDecision {
		case ask, deny:
			return nil
		}
	}
	return fmt.Errorf("the hook program %s lets a tool it does not know pass: update the profile that installed it", exe)
}

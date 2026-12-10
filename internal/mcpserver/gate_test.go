package mcpserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vukappa4/whatsapp-mcp/internal/claudecode"
	"github.com/vukappa4/whatsapp-mcp/internal/config"
	"github.com/vukappa4/whatsapp-mcp/internal/hooks"
)

// Every tool is either a read tool, read-only and allowed by name
// (hooks.ReadTools), which the gate lets pass, or a tool that acts, which
// the gate checks. The current matcher reaches every tool. A settings file
// setup-claude has not rewritten carries the first release's matcher: an
// acting tool outside its range runs only once every recorded settings
// file carries the current gate (TestStaleGateRefusesNewActingTools).
func TestEveryActingToolIsGatedByEveryMatcher(t *testing.T) {
	e := newSendEnv(t)
	tools, err := e.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	current := regexp.MustCompile(`^(?:` + hooks.PreToolMatcher + `)$`)
	for _, tl := range tools.Tools {
		read := tl.Annotations != nil && tl.Annotations.ReadOnlyHint
		if allowed := slices.Contains(hooks.ReadTools, tl.Name); allowed != read {
			t.Errorf("%s: read-only %v but allowed without asking %v", tl.Name, read, allowed)
		}
		for _, server := range []string{"whatsapp", "whatsapp-dev"} {
			name := "mcp__" + server + "__" + tl.Name
			if !current.MatchString(name) {
				t.Errorf("%s: the current matcher does not reach it", name)
			}
			if gated := hooks.Gates(name); gated == read {
				t.Errorf("%s: read-only %v but gated %v", name, read, gated)
			}
			if !read && !firstMatcher.MatchString(name) && !needsCurrentGate(tl.Name) {
				t.Errorf("%s: acts outside the first matcher's range without the daemon's check", name)
			}
		}
	}
	for tool, want := range map[string]bool{
		"whatsapp_send_message": false, "whatsapp_request_history": false, "whatsapp_send_anything": false,
		"whatsapp_read_chat": false, "whatsapp_group_create": true, "whatsapp_anything_new": true,
	} {
		if got := needsCurrentGate(tool); got != want {
			t.Errorf("needsCurrentGate(%s) = %v", tool, got)
		}
	}
}

// A tool only the current gate reaches runs only while every Claude config
// folder setup-claude recorded registers that gate. Tools the first
// release's matcher reaches run either way.
func TestStaleGateRefusesNewActingTools(t *testing.T) {
	var probeErr error
	probes := 0
	s := &Server{Profile: "dev", DataDir: filepath.Join(t.TempDir(), "dev"), Version: "test",
		ProbeGate: func(exe string) error {
			probes++
			if exe != `C:/x/whatsapp-mcp.exe` {
				t.Errorf("probed %s", exe)
			}
			return probeErr
		}}
	srv := s.NewMCP()
	ran := map[string]int{}
	for _, name := range []string{"whatsapp_group_create", "whatsapp_send_fake"} {
		addTool(srv, &mcp.Tool{Name: name, InputSchema: schemaFor[struct{}](nil), Annotations: sendAnnotations(name)},
			func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, error) {
				ran[name]++
				return textResult("done"), nil
			})
	}
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	call := func(name string) string {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if res.IsError != (text != "done") {
			t.Fatalf("%s: IsError %v with %q", name, res.IsError, text)
		}
		return text
	}
	refusedFix := func(why, fix string) {
		t.Helper()
		r := call("whatsapp_group_create")
		if !strings.Contains(r, "whatsapp_group_create refused: the WhatsApp send gate would not check it, because "+why) ||
			!strings.Contains(r, fix) {
			t.Fatalf("want refused because %q with %q, got %q", why, fix, r)
		}
	}
	refused := func(why string) {
		t.Helper()
		refusedFix(why, "`whatsapp-mcp setup-claude --profile dev`")
	}
	allowed := func() {
		t.Helper()
		if r := call("whatsapp_group_create"); r != "done" {
			t.Fatalf("refused with the current gate: %q", r)
		}
	}

	refused("setup-claude has recorded no Claude config folder for this profile")
	if call("whatsapp_send_fake") != "done" {
		t.Fatal("a tool the first matcher reaches was refused")
	}

	dir := filepath.Join(t.TempDir(), ".claude")
	file := filepath.Join(dir, "settings.json")
	if err := claudecode.Register(file, `C:\x\whatsapp-mcp.exe`, "whatsapp-dev"); err != nil {
		t.Fatal(err)
	}
	fresh, _ := os.ReadFile(file)
	stale := strings.Replace(string(fresh), hooks.PreToolMatcher, hooks.FirstPreToolMatcher, 1)
	writes := 0
	write := func(b string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
		// A new modification time for every write, whatever the clock's tick.
		writes++
		at := time.Now().Add(time.Duration(writes) * time.Minute)
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
	write(stale)
	if err := config.RecordClaudeDir(s.DataDir, dir); err != nil {
		t.Fatal(err)
	}
	refused(file + " registers an older send gate")
	write(string(fresh))
	allowed()
	write(stale)
	refused(file + " registers an older send gate")
	write(string(fresh))
	allowed()

	// Calls while nothing changed probe the hook program once.
	before := probes
	allowed()
	allowed()
	if probes != before {
		t.Fatalf("probed %d times with nothing changed", probes-before)
	}
	// Current settings that run an older hook program.
	probeErr = errors.New("the hook program C:/x/whatsapp-mcp.exe lets a tool it does not know pass")
	write(stale)
	write(string(fresh))
	refusedFix("the hook program C:/x/whatsapp-mcp.exe lets a tool it does not know pass", "Tell the user to update that profile")
	probeErr = nil
	write(stale)
	write(string(fresh))
	allowed()

	gone := filepath.Join(t.TempDir(), ".claude-work")
	if err := config.RecordClaudeDir(s.DataDir, gone); err != nil {
		t.Fatal(err)
	}
	refused(filepath.Join(gone, "settings.json") + " does not exist")
	if ran["whatsapp_group_create"] != 5 || ran["whatsapp_send_fake"] != 1 {
		t.Fatalf("runs: %v", ran)
	}
}

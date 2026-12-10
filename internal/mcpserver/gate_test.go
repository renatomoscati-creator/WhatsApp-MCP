package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vukappa4/whatsapp-mcp/internal/hooks"
)

// Every tool is either a read tool, read-only and allowed by name
// (hooks.ReadTools), which the gate lets pass, or a tool that acts, which
// the gate checks. The current matcher reaches every tool. Settings an
// install has not rewritten carry the first release's matcher: an acting
// tool outside its range runs only with a gate receipt.
func TestEveryActingToolIsGatedByEveryMatcher(t *testing.T) {
	e := newSendEnv(t)
	tools, err := e.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	current := regexp.MustCompile(`^(?:` + hooks.PreToolMatcher + `)$`)
	first := regexp.MustCompile(`^(?:` + hooks.FirstPreToolMatcher + `)$`)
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
			if inFirst, receipt := first.MatchString(name), hooks.NeedsReceipt(tl.Name); !read && inFirst == receipt {
				t.Errorf("%s: in the first matcher's range %v, needs a receipt %v", name, inFirst, receipt)
			}
		}
	}
}

// receiptEnv serves a fake acting tool only the current gate reaches and a
// fake send tool every gate reaches, counting their runs.
type receiptEnv struct {
	s   *Server
	cs  *mcp.ClientSession
	mu  sync.Mutex
	ran map[string]int
	now time.Time
}

func newReceiptEnv(t *testing.T) *receiptEnv {
	t.Helper()
	e := &receiptEnv{ran: map[string]int{}, now: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)}
	e.s = &Server{Profile: "dev", DataDir: filepath.Join(t.TempDir(), "dev"), Version: "test", Now: func() time.Time { return e.now }}
	if err := os.MkdirAll(e.s.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	srv := e.s.NewMCP()
	type groupArgs struct {
		Name         string   `json:"name"`
		Participants []string `json:"participants,omitempty"`
		Limit        float64  `json:"limit,omitempty"`
	}
	for _, name := range []string{"whatsapp_group_fake", "whatsapp_send_fake"} {
		addTool(srv, &mcp.Tool{Name: name, InputSchema: schemaFor[groupArgs](nil), Annotations: sendAnnotations(name)},
			func(context.Context, *mcp.CallToolRequest, groupArgs) (*mcp.CallToolResult, error) {
				e.mu.Lock()
				e.ran[name]++
				e.mu.Unlock()
				return textResult("done"), nil
			})
	}
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	e.cs, err = mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.cs.Close() })
	return e
}

// call runs the tool as the call id (its tool_use_id in _meta, none when
// "") and reports whether it ran, failing on any answer but the tool's own
// or the refusal.
func (e *receiptEnv) call(t *testing.T, name, id string, args map[string]any) bool {
	t.Helper()
	ran, err := e.try(name, id, args)
	if err != nil {
		t.Fatal(err)
	}
	return ran
}

func (e *receiptEnv) try(name, id string, args map[string]any) (bool, error) {
	p := &mcp.CallToolParams{Name: name, Arguments: args}
	if id != "" {
		p.Meta = mcp.Meta{hooks.ToolUseIDMeta: id}
	}
	res, err := e.cs.CallTool(context.Background(), p)
	if err != nil {
		return false, err
	}
	text := res.Content[0].(*mcp.TextContent).Text
	switch {
	case !res.IsError && text == "done":
		return true, nil
	case res.IsError && text == name+" refused: the WhatsApp send gate did not check this call. Tell the user to run `whatsapp-mcp update` and "+
		"`whatsapp-mcp setup-claude --profile dev` in this Claude config folder, then restart Claude Code.":
		return false, nil
	}
	return false, fmt.Errorf("%s: %v %q", name, res.IsError, text)
}

// leave writes the receipt the gate leaves for the call id whose arguments
// Claude Code spells as raw.
func (e *receiptEnv) leave(t *testing.T, id, name, raw string, at time.Time) {
	t.Helper()
	if err := hooks.WriteReceipt(e.s.DataDir, id, name, []byte(raw), at); err != nil {
		t.Fatal(err)
	}
}

// A tool only the current gate reaches runs by consuming the receipt for
// the very same call (tool_use_id, tool, arguments), written within
// hooks.ReceiptTTL; tools every gate reaches run without one.
func TestActingToolsNeedAReceipt(t *testing.T) {
	e := newReceiptEnv(t)
	const fake = "whatsapp_group_fake"
	args := map[string]any{"name": "Cena", "participants": []string{"p_1", "p_2"}, "limit": 3}
	// Claude Code's spelling: other key order, spacing, number form, escapes.
	raw := "{ \"participants\": [\"p_1\", \"p_2\"], \"limit\": 3.0, \"name\": \"\\u0043ena\" }"
	if e.call(t, fake, "toolu_1", args) || e.call(t, fake, "", args) {
		t.Fatal("ran without a receipt")
	}
	if !e.call(t, "whatsapp_send_fake", "", args) {
		t.Fatal("a tool every gate reaches was refused")
	}
	e.leave(t, "toolu_1", fake, raw, e.now)
	if e.call(t, fake, "toolu_1", map[string]any{"name": "Cena", "participants": []string{"p_1"}, "limit": 3}) {
		t.Fatal("ran with the receipt of other arguments")
	}
	// The user denied toolu_1: Claude Code never sends it. Another call
	// with the same arguments, or one with no id, cannot use its receipt.
	if e.call(t, fake, "toolu_2", args) || e.call(t, fake, "", args) {
		t.Fatal("ran with the receipt of another call")
	}
	if !e.call(t, fake, "toolu_1", args) {
		t.Fatal("refused with a matching receipt")
	}
	if e.call(t, fake, "toolu_1", args) {
		t.Fatal("one receipt ran two calls")
	}
	e.leave(t, "toolu_3", fake, raw, e.now.Add(-hooks.ReceiptTTL-time.Second))
	if e.call(t, fake, "toolu_3", args) {
		t.Fatal("ran with an expired receipt")
	}
	e.leave(t, "toolu_4", fake, raw, e.now.Add(-hooks.ReceiptTTL+time.Minute))
	if !e.call(t, fake, "toolu_4", args) {
		t.Fatal("refused a receipt a person took 14 minutes to confirm")
	}

	// Two calls with the same arguments at once, each with its receipt,
	// both run; a replay of either does not.
	e.leave(t, "toolu_5", fake, raw, e.now)
	e.leave(t, "toolu_6", fake, raw, e.now)
	var wg sync.WaitGroup
	results := make(chan bool, 4)
	for _, id := range []string{"toolu_5", "toolu_6", "toolu_5", "toolu_6"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ran, err := e.try(fake, id, args)
			if err != nil {
				t.Error(err)
			}
			results <- ran
		}()
	}
	wg.Wait()
	close(results)
	ran := 0
	for ok := range results {
		if ok {
			ran++
		}
	}
	if ran != 2 {
		t.Fatalf("%d of four calls ran on two receipts", ran)
	}
	if e.ran[fake] != 4 || e.ran["whatsapp_send_fake"] != 1 {
		t.Fatalf("runs: %v", e.ran)
	}
}

// The receipt the real hook leaves, from the JSON Claude Code sends it,
// runs the call the MCP client then makes with the same tool_use_id in
// _meta, as Claude Code sends it (claudecode/toolUseId).
func TestHookReceiptRunsTheCall(t *testing.T) {
	e := newReceiptEnv(t)
	root := filepath.Dir(e.s.DataDir)
	in, _ := json.Marshal(map[string]any{"session_id": "s1", "hook_event_name": "PreToolUse", "permission_mode": "default",
		"tool_use_id": "toolu_0111vz65okW8ucNM7iLcdqcr", "tool_name": "mcp__whatsapp-dev__whatsapp_group_fake", "tool_input": json.RawMessage(`{"limit": 2e0, "name": "Cena \u00e8"}`)})
	var out strings.Builder
	if err := hooks.PreTool(strings.NewReader(string(in)), &out, hooks.PreToolEnv{Dir: filepath.Join(root, "hooks"), Now: e.now, AppDir: root}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"permissionDecision":"ask"`) {
		t.Fatalf("hook: %s", out.String())
	}
	if e.call(t, "whatsapp_group_fake", "toolu_other", map[string]any{"name": "Cena è", "limit": 2}) {
		t.Fatal("the hook's receipt ran another call")
	}
	if !e.call(t, "whatsapp_group_fake", "toolu_0111vz65okW8ucNM7iLcdqcr", map[string]any{"name": "Cena è", "limit": 2}) {
		t.Fatal("the hook's receipt did not run the call")
	}
}

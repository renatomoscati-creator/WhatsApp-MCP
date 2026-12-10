package mcpserver

import (
	"context"
	"encoding/json"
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

// call runs the tool and reports whether it ran, failing on any answer but
// the tool's own or the refusal.
func (e *receiptEnv) call(t *testing.T, name string, args map[string]any) bool {
	t.Helper()
	text, isErr := call(t, e.cs, name, args)
	switch {
	case !isErr && text == "done":
		return true
	case isErr && text == name+" refused: the WhatsApp send gate did not check this call. Tell the user to run `whatsapp-mcp update` and "+
		"`whatsapp-mcp setup-claude --profile dev` in this Claude config folder, then restart Claude Code.":
		return false
	}
	t.Fatalf("%s: %v %q", name, isErr, text)
	return false
}

// leave writes the receipt the gate leaves for a call whose arguments
// Claude Code spells as raw.
func (e *receiptEnv) leave(t *testing.T, name, raw string, at time.Time) {
	t.Helper()
	if err := hooks.WriteReceipt(e.s.DataDir, name, []byte(raw), at); err != nil {
		t.Fatal(err)
	}
}

// A tool only the current gate reaches runs by consuming a receipt for the
// very same call, written within hooks.ReceiptTTL; tools every gate
// reaches run without one.
func TestActingToolsNeedAReceipt(t *testing.T) {
	e := newReceiptEnv(t)
	args := map[string]any{"name": "Cena", "participants": []string{"p_1", "p_2"}, "limit": 3}
	// Claude Code's spelling: other key order, spacing, number form, escapes.
	raw := "{ \"participants\": [\"p_1\", \"p_2\"], \"limit\": 3.0, \"name\": \"\\u0043ena\" }"
	if e.call(t, "whatsapp_group_fake", args) {
		t.Fatal("ran without a receipt")
	}
	if !e.call(t, "whatsapp_send_fake", args) {
		t.Fatal("a tool every gate reaches was refused")
	}
	e.leave(t, "whatsapp_group_fake", raw, e.now)
	if e.call(t, "whatsapp_group_fake", map[string]any{"name": "Cena", "participants": []string{"p_1"}, "limit": 3}) {
		t.Fatal("ran with the receipt of other arguments")
	}
	if e.call(t, "whatsapp_send_fake", args); !e.call(t, "whatsapp_group_fake", args) {
		t.Fatal("refused with a matching receipt")
	}
	if e.call(t, "whatsapp_group_fake", args) {
		t.Fatal("one receipt ran two calls")
	}
	e.leave(t, "whatsapp_group_fake", raw, e.now.Add(-hooks.ReceiptTTL-time.Second))
	if e.call(t, "whatsapp_group_fake", args) {
		t.Fatal("ran with an expired receipt")
	}
	e.leave(t, "whatsapp_group_fake", raw, e.now.Add(-hooks.ReceiptTTL+time.Minute))
	if !e.call(t, "whatsapp_group_fake", args) {
		t.Fatal("refused a receipt a person took 14 minutes to confirm")
	}

	// Two identical calls at once, with a receipt each, both run; a third
	// does not.
	e.leave(t, "whatsapp_group_fake", raw, e.now)
	e.leave(t, "whatsapp_group_fake", raw, e.now)
	var wg sync.WaitGroup
	results := make(chan bool, 3)
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := e.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "whatsapp_group_fake", Arguments: args})
			if err != nil {
				t.Error(err)
				return
			}
			results <- !res.IsError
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
		t.Fatalf("%d of three identical calls ran on two receipts", ran)
	}
	if e.ran["whatsapp_group_fake"] != 4 || e.ran["whatsapp_send_fake"] != 2 {
		t.Fatalf("runs: %v", e.ran)
	}
}

// The receipt the real hook leaves, from the JSON Claude Code sends it,
// runs the call the MCP client then makes.
func TestHookReceiptRunsTheCall(t *testing.T) {
	e := newReceiptEnv(t)
	root := filepath.Dir(e.s.DataDir)
	in, _ := json.Marshal(map[string]any{"session_id": "s1", "hook_event_name": "PreToolUse", "permission_mode": "default",
		"tool_name": "mcp__whatsapp-dev__whatsapp_group_fake", "tool_input": json.RawMessage(`{"limit": 2e0, "name": "Cena \u00e8"}`)})
	var out strings.Builder
	if err := hooks.PreTool(strings.NewReader(string(in)), &out, hooks.PreToolEnv{Dir: filepath.Join(root, "hooks"), Now: e.now, AppDir: root}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"permissionDecision":"ask"`) {
		t.Fatalf("hook: %s", out.String())
	}
	if !e.call(t, "whatsapp_group_fake", map[string]any{"name": "Cena è", "limit": 2}) {
		t.Fatal("the hook's receipt did not run the call")
	}
}

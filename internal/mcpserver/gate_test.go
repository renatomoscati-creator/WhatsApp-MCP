package mcpserver

import (
	"context"
	"regexp"
	"slices"
	"testing"

	"github.com/vukappa4/whatsapp-mcp/internal/hooks"
)

// Every tool is either a read tool, read-only and allowed by name
// (hooks.ReadTools), which the gate lets pass, or a tool that acts, which
// the gate checks. The current matcher reaches every tool. A settings file
// setup-claude has not rewritten carries the first release's matcher: an
// acting tool outside its range would run ungated there.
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
			if !read && !first.MatchString(name) {
				t.Errorf("%s: acts outside the first matcher's range", name)
			}
		}
	}
}

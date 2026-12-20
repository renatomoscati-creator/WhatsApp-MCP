package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vukappa4/whatsapp-mcp/internal/config"
	"github.com/vukappa4/whatsapp-mcp/internal/hooks"
)

func setReadOnly(t *testing.T, e *sendEnv, content string) {
	t.Helper()
	if err := os.MkdirAll(e.srv.DataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.SettingsFile(e.srv.DataDir), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func toolNames(t *testing.T, e *sendEnv) []string {
	t.Helper()
	res, err := e.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	return names
}

func TestReadOnlyListsOnlyReadTools(t *testing.T) {
	e := newSendEnv(t)
	if n := toolNames(t, e); !slices.Contains(n, toolSendMessage) {
		t.Fatalf("read-write lacks the send tool: %v", n)
	}
	setReadOnly(t, e, `{"read_only": true}`)
	names := toolNames(t, e)
	slices.Sort(names)
	want := slices.Clone(hooks.ReadTools)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("tools %v, want %v", names, want)
	}
}

func TestReadOnlyRefusesWritesAndTogglesLive(t *testing.T) {
	e := newSendEnv(t)
	e.fake.onWA["393331234567"] = true
	send := map[string]any{"to": "+39 333 123 4567", "text": "ciao"}
	setReadOnly(t, e, `{"read_only": true}`)
	text, isErr := call(t, e.cs, toolSendMessage, send)
	if !isErr || !strings.Contains(text, "read-only mode is on: nothing is sent. Set read_only to false in "+config.SettingsFile(e.srv.DataDir)+" to allow sending.") {
		t.Fatalf("%v %s", isErr, text)
	}
	if _, isErr := call(t, e.cs, toolGroupCreate, map[string]any{"name": "x", "participants": []string{"+393331234567"}}); !isErr {
		t.Fatal("group create ran in read-only mode")
	}
	if text, isErr := call(t, e.cs, toolStatus, nil); isErr || !strings.Contains(text, "Mode: read-only") {
		t.Fatalf("status: %v %s", isErr, text)
	}
	if n := len(e.fake.sends()); n != 0 {
		t.Fatalf("sends %d", n)
	}
	// Toggle off: the next request sends, no restart.
	setReadOnly(t, e, `{"read_only": false}`)
	if text, isErr := call(t, e.cs, toolSendMessage, send); isErr {
		t.Fatalf("after toggle off: %s", text)
	}
	if text, _ := call(t, e.cs, toolStatus, nil); !strings.Contains(text, "Mode: read-write") {
		t.Fatalf("status: %s", text)
	}
	if n := len(e.fake.sends()); n != 1 {
		t.Fatalf("sends %d", n)
	}
}

func TestReadOnlyFailsClosed(t *testing.T) {
	e := newSendEnv(t)
	// Never read successfully and unreadable: read-only.
	setReadOnly(t, e, `{not json`)
	if !e.srv.readOnly() {
		t.Fatal("unreadable settings before any good read must be read-only")
	}
	// Last known value holds across a broken file, both ways.
	setReadOnly(t, e, `{"read_only": false}`)
	if e.srv.readOnly() {
		t.Fatal("read_only false not read")
	}
	setReadOnly(t, e, `{not json`)
	if e.srv.readOnly() {
		t.Fatal("last known false must hold")
	}
	setReadOnly(t, e, `{"read_only": true}`)
	e.srv.readOnly()
	if err := os.Remove(filepath.Join(config.SettingsFile(e.srv.DataDir))); err != nil {
		t.Fatal(err)
	}
	// A missing file is the default (read-write), not an error.
	if e.srv.readOnly() {
		t.Fatal("missing file is read-write")
	}
	// Another key wrong: read_only still honoured.
	setReadOnly(t, e, `{"read_only": true, "typo_key": 1}`)
	if !e.srv.readOnly() {
		t.Fatal("read_only ignored because of an unrelated bad key")
	}
}

func TestReadOnlyRefusesUnknownTool(t *testing.T) {
	e := newSendEnv(t)
	setReadOnly(t, e, `{"read_only": true}`)
	text, isErr := call(t, e.cs, "whatsapp_made_up", nil)
	if !isErr || !strings.Contains(text, "read-only mode is on") {
		t.Fatalf("%v %s", isErr, text)
	}
}

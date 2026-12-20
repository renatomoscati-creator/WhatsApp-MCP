package mcpserver

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/vukappa4/whatsapp-mcp/internal/pacing"
)

// typingSender is a fakeSender that records the typing indicator too.
type typingSender struct {
	*fakeSender
	mu     sync.Mutex
	events []string
}

func (f *typingSender) SendChatPresence(_ context.Context, to types.JID, composing bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, map[bool]string{true: "composing", false: "paused"}[composing]+" "+to.User)
	return nil
}

// fakeClock makes the pacer instant: Sleep moves the time and records the wait.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return nil
}

func pacedEnv(t *testing.T, l pacing.Limits) (*sendEnv, *typingSender, *fakeClock) {
	t.Helper()
	ts := &typingSender{}
	clk := &fakeClock{now: t0}
	e := newSendEnvWith(t, func(e *sendEnv) {
		ts.fakeSender = e.fake
		e.srv.Sender = ts
		e.srv.Pace = &pacing.Pacer{Now: clk.Now, Sleep: clk.Sleep, Rand: func() float64 { return 0.5 }, Limits: func() pacing.Limits { return l }}
	})
	return e, ts, clk
}

func TestPacingTypesThenSends(t *testing.T) {
	e, ts, clk := pacedEnv(t, pacing.Defaults())
	e.fake.onWA["393331234567"] = true
	text, isErr := call(t, e.cs, toolSendMessage, map[string]any{"to": "+39 333 123 4567", "text": "ciao come stai"})
	if isErr || !strings.Contains(text, "Sent the message") {
		t.Fatalf("%v %s", isErr, text)
	}
	if len(ts.events) != 2 || !strings.HasPrefix(ts.events[0], "composing ") || !strings.HasPrefix(ts.events[1], "paused ") {
		t.Fatalf("events %v", ts.events)
	}
	if len(clk.sleeps) != 1 || clk.sleeps[0] < pacing.TypingMin || clk.sleeps[0] > pacing.TypingMax {
		t.Fatalf("sleeps %v", clk.sleeps)
	}
	// A second message right after waits for the gap (typing runs inside it).
	call(t, e.cs, toolSendMessage, map[string]any{"to": "+39 333 123 4567", "text": "ok"})
	if len(e.fake.sends()) != 2 {
		t.Fatalf("sends %d", len(e.fake.sends()))
	}
}

func TestPacingCapRefusesWithoutSending(t *testing.T) {
	l := pacing.Defaults()
	l.MinGap, l.MaxGap, l.PerMinute = 0, 0, 1
	e, _, _ := pacedEnv(t, l)
	e.fake.onWA["393331234567"] = true
	if text, isErr := call(t, e.cs, toolSendMessage, map[string]any{"to": "+39 333 123 4567", "text": "uno"}); isErr {
		t.Fatal(text)
	}
	text, isErr := call(t, e.cs, toolSendMessage, map[string]any{"to": "+39 333 123 4567", "text": "due"})
	if !isErr || !strings.Contains(text, "1 actions per minute") || !strings.Contains(text, "Do not retry sooner") || !strings.Contains(text, "resets") {
		t.Fatalf("%v %s", isErr, text)
	}
	if n := len(e.fake.sends()); n != 1 {
		t.Fatalf("sends %d", n)
	}
}

func TestPacingNewChatCap(t *testing.T) {
	l := pacing.Defaults()
	l.MinGap, l.MaxGap, l.NewChatsPerDay = 0, 0, 1
	e, _, _ := pacedEnv(t, l)
	e.fake.onWA["393331234567"], e.fake.onWA["393331234568"] = true, true
	if text, isErr := call(t, e.cs, toolSendMessage, map[string]any{"to": "+39 333 123 4567", "text": "uno"}); isErr {
		t.Fatal(text)
	}
	text, isErr := call(t, e.cs, toolSendMessage, map[string]any{"to": "+39 333 123 4568", "text": "due"})
	if !isErr || !strings.Contains(text, "first messages to new chats per day") {
		t.Fatalf("%v %s", isErr, text)
	}
}

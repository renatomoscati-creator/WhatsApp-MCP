package pacing

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/vukappa4/whatsapp-mcp/internal/config"
)

// clock is a fake time source: Sleep advances it and records the pause.
type clock struct {
	now    time.Time
	sleeps []time.Duration
}

func (c *clock) Now() time.Time { return c.now }
func (c *clock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return nil
}

var t0 = time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)

// newPacer returns a pacer with Rand fixed at r (0 = shortest gap, jitter -20%).
func newPacer(l Limits, r float64) (*Pacer, *clock) {
	c := &clock{now: t0}
	return &Pacer{Now: c.Now, Sleep: c.Sleep, Rand: func() float64 { return r }, Limits: func() Limits { return l }}, c
}

func total(ds []time.Duration) (t time.Duration) {
	for _, d := range ds {
		t += d
	}
	return t
}

func TestGapWaitsInsteadOfRefusing(t *testing.T) {
	p, c := newPacer(Defaults(), 0)
	if err := p.Admit(context.Background(), Action{}, nil); err != nil || len(c.sleeps) != 0 {
		t.Fatalf("first action: %v, sleeps %v", err, c.sleeps)
	}
	c.now = c.now.Add(500 * time.Millisecond)
	if err := p.Admit(context.Background(), Action{}, nil); err != nil {
		t.Fatal(err)
	}
	if got := total(c.sleeps); got != DefaultMinGap-500*time.Millisecond {
		t.Fatalf("waited %v, want the rest of the %v gap", got, DefaultMinGap)
	}
	// Late enough: no wait.
	c.sleeps = nil
	c.now = c.now.Add(time.Minute)
	if err := p.Admit(context.Background(), Action{}, nil); err != nil || len(c.sleeps) != 0 {
		t.Fatalf("late action waited %v (%v)", c.sleeps, err)
	}
}

func TestGapIsRandomizedWithinBounds(t *testing.T) {
	for _, tc := range []struct {
		r    float64
		want time.Duration
	}{{0, DefaultMinGap}, {0.999999, DefaultMaxGap}} {
		p, c := newPacer(Defaults(), tc.r)
		p.Admit(context.Background(), Action{}, nil)
		p.Admit(context.Background(), Action{}, nil)
		if got := total(c.sleeps); got < tc.want-time.Millisecond || got > tc.want {
			t.Fatalf("rand %v: gap %v, want about %v", tc.r, got, tc.want)
		}
	}
}

func TestTypingDurationClamp(t *testing.T) {
	l := Defaults()
	for _, tc := range []struct {
		n        int
		rnd      float64
		min, max time.Duration
	}{
		{1, 0.5, TypingMin, TypingMin},                              // short text: the floor
		{20, 0.5, 1200 * time.Millisecond, 1200 * time.Millisecond}, // 20 x 60 ms, no jitter
		{20, 0, 960 * time.Millisecond, 1000 * time.Millisecond},    // -20% falls under the floor
		{100000, 0.99, TypingMax, TypingMax},                        // long text: the ceiling, jitter included
	} {
		if got := l.TypingFor(tc.n, tc.rnd); got < tc.min || got > tc.max {
			t.Errorf("TypingFor(%d, %v) = %v, want %v..%v", tc.n, tc.rnd, got, tc.min, tc.max)
		}
	}
}

func TestTypingSequenceAndLatency(t *testing.T) {
	p, c := newPacer(Defaults(), 0.5)
	var events []string
	typing := func(_ context.Context, on bool) error {
		events = append(events, map[bool]string{true: "composing", false: "paused"}[on])
		return nil
	}
	p.Admit(context.Background(), Action{TextLen: 20}, typing) // first: no gap, 1.2 s typing
	if len(events) != 2 || events[0] != "composing" || events[1] != "paused" {
		t.Fatalf("events %v", events)
	}
	if got := total(c.sleeps); got != 1200*time.Millisecond {
		t.Fatalf("typing slept %v", got)
	}
	// Typing counts inside the gap: a long text right after adds max(gap, typing), not the sum.
	start := c.now
	p.Admit(context.Background(), Action{TextLen: 100000}, typing)
	if added := c.now.Sub(start); added > TypingMax+time.Second {
		t.Fatalf("one message added %v", added)
	}
}

func TestTypingSkippedNearDeadline(t *testing.T) {
	p, c := newPacer(Defaults(), 0.5)
	called := false
	typing := func(context.Context, bool) error { called = true; return nil }
	c.now = time.Now() // the context's deadline runs on the real clock
	ctx, cancel := context.WithDeadline(context.Background(), c.now.Add(3*time.Second))
	defer cancel()
	if err := p.Admit(ctx, Action{TextLen: 50}, typing); err != nil || called || len(c.sleeps) != 0 {
		t.Fatalf("typing near the deadline: err %v called %v sleeps %v", err, called, c.sleeps)
	}
}

func TestMinuteCapAndReset(t *testing.T) {
	l := Defaults()
	l.MinGap, l.MaxGap = 0, 0
	p, c := newPacer(l, 0)
	for i := 0; i < DefaultPerMinute; i++ {
		if err := p.Admit(context.Background(), Action{}, nil); err != nil {
			t.Fatalf("action %d: %v", i, err)
		}
		c.now = c.now.Add(time.Second)
	}
	err := p.Admit(context.Background(), Action{}, nil)
	var ce *CapError
	if !errors.As(err, &ce) || ce.Cap != "8 actions per minute" || !ce.ResetAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("got %v (%+v)", err, ce)
	}
	c.now = t0.Add(time.Minute + time.Second)
	if err := p.Admit(context.Background(), Action{}, nil); err != nil {
		t.Fatalf("after reset: %v", err)
	}
	// A refused action is not counted and waits for nothing.
	if len(c.sleeps) != 0 {
		t.Fatalf("slept %v", c.sleeps)
	}
}

func TestHourCapAndReset(t *testing.T) {
	l := Defaults()
	l.MinGap, l.MaxGap = 0, 0
	p, c := newPacer(l, 0)
	for i := 0; i < DefaultPerHour; i++ {
		c.now = t0.Add(time.Duration(i) * 50 * time.Second) // 7 a minute at most: under the minute cap
		if err := p.Admit(context.Background(), Action{}, nil); err != nil {
			t.Fatalf("action %d: %v", i, err)
		}
	}
	var ce *CapError
	if err := p.Admit(context.Background(), Action{}, nil); !errors.As(err, &ce) || ce.Cap != "60 actions per hour" || !ce.ResetAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("got %v (%+v)", err, ce)
	}
	c.now = t0.Add(time.Hour + time.Second)
	if err := p.Admit(context.Background(), Action{}, nil); err != nil {
		t.Fatalf("after reset: %v", err)
	}
}

func TestNewChatCapAndReset(t *testing.T) {
	l := Defaults()
	l.MinGap, l.MaxGap = 0, 0
	p, c := newPacer(l, 0)
	for i := 0; i < DefaultNewChatsPerDay; i++ {
		c.now = t0.Add(time.Duration(i) * 10 * time.Minute)
		if err := p.Admit(context.Background(), Action{NewChat: true}, nil); err != nil {
			t.Fatalf("new chat %d: %v", i, err)
		}
	}
	var ce *CapError
	if err := p.Admit(context.Background(), Action{NewChat: true}, nil); !errors.As(err, &ce) || ce.ResetAt != t0.Add(24*time.Hour) {
		t.Fatalf("got %v", err)
	}
	// Known chats still go out.
	if err := p.Admit(context.Background(), Action{}, nil); err != nil {
		t.Fatalf("known chat refused: %v", err)
	}
	c.now = t0.Add(24*time.Hour + time.Second)
	if err := p.Admit(context.Background(), Action{NewChat: true}, nil); err != nil {
		t.Fatalf("after reset: %v", err)
	}
}

func TestGapOnlyDoesNotCount(t *testing.T) {
	l := Defaults()
	l.MinGap, l.MaxGap = 0, 0
	p, _ := newPacer(l, 0)
	for i := 0; i < 3*DefaultPerMinute; i++ {
		if err := p.Admit(context.Background(), Action{GapOnly: true}, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestContextCancelDuringWait(t *testing.T) {
	p, _ := newPacer(Defaults(), 0)
	p.Admit(context.Background(), Action{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Admit(ctx, Action{}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if len(p.actions) != 1 {
		t.Fatalf("a cancelled action was counted: %d", len(p.actions))
	}
}

func TestStatePersistsAcrossRestart(t *testing.T) {
	l := Defaults()
	l.MinGap, l.MaxGap = 0, 0
	file := filepath.Join(t.TempDir(), "pacing.json")
	p, c := newPacer(l, 0)
	p.File = file
	for i := 0; i < DefaultPerMinute; i++ {
		if err := p.Admit(context.Background(), Action{NewChat: i == 0}, nil); err != nil {
			t.Fatal(err)
		}
	}
	q := &Pacer{Now: c.Now, Sleep: c.Sleep, Rand: func() float64 { return 0 }, Limits: func() Limits { return l }, File: file}
	var ce *CapError
	if err := q.Admit(context.Background(), Action{}, nil); !errors.As(err, &ce) {
		t.Fatalf("restarted pacer forgot the cap: %v", err)
	}
	if len(q.newChats) != 1 {
		t.Fatalf("new chats %d", len(q.newChats))
	}
}

func TestOverrides(t *testing.T) {
	off := false
	l := Defaults().With(&config.PacingSettings{MinGapSeconds: 10, PerMinute: 3, Typing: &off, PerHour: -1})
	if l.MinGap != 10*time.Second || l.MaxGap != 10*time.Second || l.PerMinute != 3 || l.PerHour != DefaultPerHour || l.Typing {
		t.Fatalf("%+v", l)
	}
}

func TestFutureTimestampsAreClamped(t *testing.T) {
	p, c := newPacer(Defaults(), 0.5)
	p.loaded = true
	p.last = t0.Add(24 * time.Hour) // clock went back, or a wrong state file
	p.actions = []time.Time{t0.Add(48 * time.Hour)}
	if err := p.Admit(context.Background(), Action{}, nil); err != nil {
		t.Fatal(err)
	}
	if got := total(c.sleeps); got > DefaultMaxGap {
		t.Fatalf("waited %v on a future timestamp", got)
	}
	if p.actions[0].After(t0.Add(DefaultMaxGap)) {
		t.Fatalf("future action kept: %v", p.actions[0])
	}
}

func TestGapOverridesAreClamped(t *testing.T) {
	l := Defaults().With(&config.PacingSettings{MinGapSeconds: 5000, MaxGapSeconds: 9000})
	if l.MinGap != GapCeiling || l.MaxGap != GapCeiling {
		t.Fatalf("%+v", l)
	}
}

func TestVetoRefusesUncounted(t *testing.T) {
	p, _ := newPacer(Defaults(), 0)
	veto := errors.New("no")
	if err := p.Admit(context.Background(), Action{Veto: func() error { return veto }}, nil); !errors.Is(err, veto) {
		t.Fatal(err)
	}
	if len(p.actions) != 0 || !p.last.IsZero() {
		t.Fatal("a vetoed action was recorded")
	}
}

// Package pacing slows and caps the daemon's outgoing actions so that the
// linked account does not look like a bot to WhatsApp: a typing indicator
// before text, a random gap between actions, and rolling caps per minute,
// per hour and on messages to chats never written to.
//
// The ideas come from FelixIsaac/whatsapp-mcp-extended (MIT), internal/antiban:
// a randomized delay between sends, a typing delay proportional to the text
// length with a ceiling, and a persisted daily counter. No code is copied.
package pacing

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/vukappa4/whatsapp-mcp/internal/config"
)

// The default limits, all in one place. Gap and caps are the maintainer's
// choice, more conservative than the Felix defaults (1.5-4 s delay): a person
// does not message faster than that. Typing is 60 ms per character, clamped
// (Felix: 30 ms per character, at most 3 s), with 20% jitter.
const (
	DefaultMinGap         = 2 * time.Second // shortest pause between two outgoing actions
	DefaultMaxGap         = 5 * time.Second // longest
	DefaultPerMinute      = 8               // outgoing actions in any 60 s
	DefaultPerHour        = 60              // outgoing actions in any 60 min
	DefaultNewChatsPerDay = 10              // first messages to chats never written to, in any 24 h
	TypingPerChar         = 60 * time.Millisecond
	TypingMin             = time.Second      // shortest "composing" before a text
	TypingMax             = 5 * time.Second  // longest: one message adds at most about this much latency
	TypingJitter          = 0.2              // +-20% on the typing duration
	GapCeiling            = 30 * time.Second // config.json cannot set a gap above this
	pausedTimeout         = 5 * time.Second  // the "paused" presence after typing
	// MaxDelay bounds what pacing adds to one action: the longest gap, the
	// longest typing and the paused presence, taken as a sum to be safe.
	MaxDelay       = GapCeiling + TypingMax + pausedTimeout
	deadlineMargin = 5 * time.Second // typing is skipped when the request's deadline is closer than wait+margin
)

// Limits are the pacing parameters in force.
type Limits struct {
	MinGap, MaxGap time.Duration
	PerMinute      int
	PerHour        int
	NewChatsPerDay int
	Typing         bool
}

// Defaults are the built-in limits.
func Defaults() Limits {
	return Limits{DefaultMinGap, DefaultMaxGap, DefaultPerMinute, DefaultPerHour, DefaultNewChatsPerDay, true}
}

// With applies the config.json overrides to l. Zero or negative values keep
// the default; a maximum gap below the minimum is raised to it.
func (l Limits) With(o *config.PacingSettings) Limits {
	if o == nil {
		return l
	}
	if o.MinGapSeconds > 0 {
		l.MinGap = time.Duration(o.MinGapSeconds * float64(time.Second))
	}
	if o.MaxGapSeconds > 0 {
		l.MaxGap = time.Duration(o.MaxGapSeconds * float64(time.Second))
	}
	l.MinGap, l.MaxGap = min(l.MinGap, GapCeiling), min(l.MaxGap, GapCeiling)
	if l.MaxGap < l.MinGap {
		l.MaxGap = l.MinGap
	}
	if o.PerMinute > 0 {
		l.PerMinute = o.PerMinute
	}
	if o.PerHour > 0 {
		l.PerHour = o.PerHour
	}
	if o.NewChatsPerDay > 0 {
		l.NewChatsPerDay = o.NewChatsPerDay
	}
	if o.Typing != nil {
		l.Typing = *o.Typing
	}
	return l
}

// Action is one outgoing action about to hit WhatsApp.
type Action struct {
	TextLen int  // characters of a text message: typing is simulated when > 0
	NewChat bool // a first message to a chat never written to
	// Veto, when set, runs before the wait and again just before the action is
	// recorded; an error from it refuses the action uncounted.
	Veto    func() error
	GapOnly bool // waits for the gap but does not count toward the caps (history requests)
}

// CapError is a refused action: a rolling cap is full.
type CapError struct {
	Cap     string    // "8 actions per minute"
	ResetAt time.Time // when the oldest counted action leaves the window
}

func (e *CapError) Error() string { return "pacing cap reached: " + e.Cap }

// Pacer admits outgoing actions one by one. Its zero value is unusable: set
// Now, Sleep, Rand and Limits (New does).
type Pacer struct {
	Now    func() time.Time
	Sleep  func(ctx context.Context, d time.Duration) error // returns ctx.Err() when cancelled
	Rand   func() float64                                   // [0, 1)
	Limits func() Limits                                    // read on every action: config.json changes apply at once
	File   string                                           // persisted state; empty keeps it in memory only
	Log    *slog.Logger

	mu       sync.Mutex
	loaded   bool
	last     time.Time
	actions  []time.Time // counted actions of the last hour
	newChats []time.Time // first messages of the last 24 h
}

// New returns a Pacer on the real clock; file is its state file.
func New(file string, limits func() Limits, log *slog.Logger) *Pacer {
	return &Pacer{Now: time.Now, Sleep: sleep, Rand: rand.Float64, Limits: limits, File: file, Log: log}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// TypingFor is how long "composing" lasts for a text of n characters.
func (l Limits) TypingFor(n int, rnd float64) time.Duration {
	d := time.Duration(n) * TypingPerChar
	d = time.Duration(float64(d) * (1 + TypingJitter*(2*rnd-1)))
	return min(max(d, TypingMin), TypingMax)
}

// Typing sets "composing" (true) or "paused" (false) in the chat of the action.
type Typing func(ctx context.Context, composing bool) error

// Admit blocks until the action may go out, then records it. It returns a
// *CapError when a cap is full (nothing waits then), and ctx's error when ctx
// ends while waiting. typing may be nil.
//
// The typing time counts inside the gap: the total added latency is the larger
// of the two, never their sum, and at most max(MaxGap, TypingMax).
func (p *Pacer) Admit(ctx context.Context, a Action, typing Typing) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := p.Limits()
	now := p.Now()
	p.load()
	p.clampFuture(now)
	p.prune(now)
	if a.Veto != nil {
		if err := a.Veto(); err != nil {
			return err
		}
	}
	if !a.GapOnly {
		if err := p.check(now, l, a); err != nil {
			return err
		}
	}
	var wait time.Duration
	if !p.last.IsZero() {
		gap := l.MinGap + time.Duration(p.Rand()*float64(l.MaxGap-l.MinGap))
		wait = max(p.last.Add(gap).Sub(now), 0)
	}
	var typ time.Duration
	if a.TextLen > 0 && typing != nil && l.Typing {
		typ = l.TypingFor(a.TextLen, p.Rand())
		// Never let the simulation make the request time out.
		if dl, ok := ctx.Deadline(); ok && dl.Sub(now) < max(wait, typ)+deadlineMargin {
			typ = 0
		}
	}
	if idle := wait - typ; idle > 0 {
		if err := p.Sleep(ctx, idle); err != nil {
			return err
		}
	}
	if typ > 0 {
		if err := typing(ctx, true); err != nil {
			p.log().Debug("typing indicator", "err", err)
			typ = 0
		}
	}
	if typ > 0 {
		err := p.Sleep(ctx, typ)
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pausedTimeout)
		if perr := typing(pctx, false); perr != nil {
			p.log().Debug("typing indicator", "err", perr)
		}
		cancel()
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.Veto != nil {
		if err := a.Veto(); err != nil {
			return err
		}
	}
	p.record(p.Now(), a)
	return nil
}

func (p *Pacer) check(now time.Time, l Limits, a Action) *CapError {
	inMinute := 0
	var oldestMinute time.Time
	for _, t := range p.actions {
		if now.Sub(t) < time.Minute {
			if inMinute == 0 {
				oldestMinute = t
			}
			inMinute++
		}
	}
	switch {
	case inMinute >= l.PerMinute:
		return &CapError{fmt.Sprintf("%d actions per minute", l.PerMinute), oldestMinute.Add(time.Minute)}
	case len(p.actions) >= l.PerHour:
		return &CapError{fmt.Sprintf("%d actions per hour", l.PerHour), p.actions[0].Add(time.Hour)}
	case a.NewChat && len(p.newChats) >= l.NewChatsPerDay:
		return &CapError{fmt.Sprintf("%d first messages to new chats per day", l.NewChatsPerDay), p.newChats[0].Add(24 * time.Hour)}
	}
	return nil
}

// clampFuture pulls timestamps after now (the clock went back, or the state
// file is wrong) to now, so a wait or a cap never lasts longer than its window.
func (p *Pacer) clampFuture(now time.Time) {
	if p.last.After(now) {
		p.last = now
	}
	for _, ts := range [][]time.Time{p.actions, p.newChats} {
		for i, t := range ts {
			if t.After(now) {
				ts[i] = now
			}
		}
	}
}

func (p *Pacer) prune(now time.Time) {
	p.actions = after(p.actions, now.Add(-time.Hour))
	p.newChats = after(p.newChats, now.Add(-24*time.Hour))
}

func after(ts []time.Time, cut time.Time) []time.Time {
	i := 0
	for i < len(ts) && !ts[i].After(cut) {
		i++
	}
	return ts[i:]
}

func (p *Pacer) record(now time.Time, a Action) {
	p.last = now
	if !a.GapOnly {
		p.actions = append(p.actions, now)
		if a.NewChat {
			p.newChats = append(p.newChats, now)
		}
	}
	p.save()
}

func (p *Pacer) log() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

// state is the persisted form: unix milliseconds. Caps survive a restart, so
// restarting the daemon is no way around them.
type state struct {
	Last     int64   `json:"last"`
	Actions  []int64 `json:"actions"`
	NewChats []int64 `json:"new_chats"`
}

func (p *Pacer) load() {
	if p.loaded {
		return
	}
	p.loaded = true
	if p.File == "" {
		return
	}
	b, err := os.ReadFile(p.File)
	if err != nil {
		if !os.IsNotExist(err) {
			p.log().Warn("read pacing state", "err", err)
		}
		return
	}
	var s state
	if err := json.Unmarshal(b, &s); err != nil {
		p.log().Warn("pacing state unreadable, starting empty", "err", err)
		return
	}
	conv := func(ms []int64) []time.Time {
		out := make([]time.Time, len(ms))
		for i, m := range ms {
			out[i] = time.UnixMilli(m)
		}
		return out
	}
	p.last, p.actions, p.newChats = time.UnixMilli(s.Last), conv(s.Actions), conv(s.NewChats)
}

func (p *Pacer) save() {
	if p.File == "" {
		return
	}
	conv := func(ts []time.Time) []int64 {
		out := make([]int64, len(ts))
		for i, t := range ts {
			out[i] = t.UnixMilli()
		}
		return out
	}
	b, _ := json.Marshal(state{p.last.UnixMilli(), conv(p.actions), conv(p.newChats)})
	tmp, err := os.CreateTemp(filepath.Dir(p.File), "pacing-*.tmp")
	if err == nil {
		_, werr := tmp.Write(b)
		cerr := tmp.Close()
		if err = werr; err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp.Name(), p.File)
		}
		if err != nil {
			os.Remove(tmp.Name())
		}
	}
	if err != nil {
		p.log().Warn("save pacing state", "err", err)
	}
}

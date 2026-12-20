package mcpserver

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/types"

	"github.com/vukappa4/whatsapp-mcp/internal/config"
	"github.com/vukappa4/whatsapp-mcp/internal/pacing"
)

// ChatPresencer is the optional part of a Sender that shows "typing..." in a
// chat. A Sender without it sends without the typing simulation.
type ChatPresencer interface {
	SendChatPresence(ctx context.Context, to types.JID, composing bool) error
}

var errReadOnly = errors.New("read-only mode")

// NewPacer builds the daemon's pacer: state in <dataDir>/pacing.json, limits
// from the defaults and the "pacing" object of config.json, read per action.
func (s *Server) NewPacer() *pacing.Pacer {
	return pacing.New(filepath.Join(s.DataDir, "pacing.json"), func() pacing.Limits {
		st, err := config.LoadSettings(s.DataDir)
		if err != nil {
			return pacing.Defaults() // a broken config.json never loosens the limits
		}
		return pacing.Defaults().With(st.Pacing)
	}, s.Log)
}

// paced waits until the action may go out (see pacing.Pacer.Admit) and
// returns nil, or the result that refuses it. not starts the refusal
// ("Not sent", "Not changed"). to is the chat to show "typing..." in, when
// the action is a text. Server.Pace nil: no pacing.
func (s *Server) paced(ctx context.Context, not string, a pacing.Action, to types.JID) *mcp.CallToolResult {
	if s.readOnly() {
		res, _ := errResult("%s", s.readOnlyMessage())
		return res
	}
	if s.Pace == nil {
		return nil
	}
	// A call queued behind the send lock may outlive a switch to read-only.
	a.Veto = func() error {
		if s.readOnly() {
			return errReadOnly
		}
		return nil
	}
	var typing pacing.Typing
	if cp, ok := s.Sender.(ChatPresencer); ok && a.TextLen > 0 {
		typing = func(ctx context.Context, composing bool) error { return cp.SendChatPresence(ctx, to, composing) }
	}
	err := s.Pace.Admit(ctx, a, typing)
	var ce *pacing.CapError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errReadOnly):
		res, _ := errResult("%s", s.readOnlyMessage())
		return res
	case errors.As(err, &ce):
		now := s.now()
		res, _ := errResult("%s: %s. It resets %s (in %s). Do not retry sooner: more sends only raise the ban risk.",
			not, ce.Error(), fmtTS(ce.ResetAt.Unix(), now), ce.ResetAt.Sub(now).Round(time.Second))
		return res
	}
	res, _ := errResult("%s: the request ended while waiting for the send pacing (%v). Nothing was sent.", not, err)
	return res
}

package wa

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/vukappa4/whatsapp-mcp/internal/store"
)

// GroupMembersOf lists a group's members as WhatsApp lists them. A
// participant with an error is one a creation could not add.
func GroupMembersOf(info *types.GroupInfo) []store.GroupMember {
	out := make([]store.GroupMember, 0, len(info.Participants))
	for _, p := range info.Participants {
		if p.JID.IsEmpty() || p.Error != 0 {
			continue
		}
		m := store.GroupMember{JID: p.JID.ToNonAD().String(), Admin: p.IsAdmin}
		if p.JID.Server == types.HiddenUserServer && !p.PhoneNumber.IsEmpty() {
			m.PhoneJID = p.PhoneNumber.ToNonAD().String()
		}
		out = append(out, m)
	}
	return out
}

// StoreGroupInfo stores what WhatsApp lists for a group at at: its name, its
// description when it has one, and its members. It returns the group's chat id.
func StoreGroupInfo(ctx context.Context, e store.Execer, info *types.GroupInfo, at time.Time) (int64, error) {
	id, err := store.EnsureChat(ctx, e, info.JID.String(), "group")
	if err != nil {
		return 0, err
	}
	if err := store.SetChatName(ctx, e, id, info.Name); err != nil {
		return 0, err
	}
	if info.Topic != "" {
		if _, err := e.ExecContext(ctx, `UPDATE chats SET description = ? WHERE id = ?`, info.Topic, id); err != nil {
			return 0, err
		}
	}
	return id, store.ReplaceGroupMembers(ctx, e, id, GroupMembersOf(info), at.Unix())
}

// selfJIDs are my own phone JID and LID, as strings.
func (in *Ingestor) selfJIDs() []string {
	pn, lid := in.self()
	var out []string
	for _, j := range []types.JID{pn, lid} {
		if !j.IsEmpty() {
			out = append(out, j.ToNonAD().String())
		}
	}
	return out
}

// userJIDs normalizes the JIDs of a group change to non-AD user JIDs.
func userJIDs(js []string) []string {
	var out []string
	for _, s := range js {
		if j := parseJIDOrEmpty(s); !j.IsEmpty() {
			out = append(out, j.ToNonAD().String())
		}
	}
	return out
}

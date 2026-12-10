package wa

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// members lists a group's stored members as "jid/phone_jid/admin", sorted by jid.
func members(t *testing.T, in *Ingestor, g types.JID) string {
	t.Helper()
	rows, err := in.DB.Query(`SELECT m.jid || '/' || m.phone_jid || '/' || m.admin FROM group_members m
		JOIN chats c ON c.id = m.chat_id WHERE c.jid = ? ORDER BY m.jid`, g.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

// The name refresh stores each joined group's member list as WhatsApp lists
// it (a LID with its phone number); live changes after it apply on top, and
// a group no longer joined loses its list.
func TestGroupMembersFromRefreshAndChanges(t *testing.T) {
	in := newIngestor(t)
	ctx := context.Background()
	giulia := types.NewJID("222222222222222", types.HiddenUserServer)
	giuliaPN := types.NewJID("393332222222", types.DefaultUserServer)
	luca := types.NewJID("393333333333", types.DefaultUserServer)
	other := types.NewJID("120363000000000005", types.GroupServer)
	info := func(j types.JID) *types.GroupInfo {
		return &types.GroupInfo{JID: j, GroupName: types.GroupName{Name: "Calcetto"}, Participants: []types.GroupParticipant{
			{JID: myLID, LID: myLID, PhoneNumber: myPN, IsAdmin: true, IsSuperAdmin: true},
			{JID: giulia, LID: giulia, PhoneNumber: giuliaPN},
			{JID: marcoL, LID: marcoL},
		}}
	}
	now := t0.Add(time.Hour)
	fake := &fakeGroups{joined: []*types.GroupInfo{info(group), info(other)}}
	r := nameRefresh{db: in.DB, api: fake, now: func() time.Time { return now }, log: func(string, ...any) {}}
	if err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	want := marcoL.String() + "//0 " + giulia.String() + "/" + giuliaPN.String() + "/0 " + myLID.String() + "/" + myPN.String() + "/1"
	if got := members(t, in, group); got != want {
		t.Fatalf("members after refresh:\n got %s\nwant %s", got, want)
	}

	// A change older than the list is in it already; a newer one applies.
	change := func(at time.Time, ev events.GroupInfo) {
		t.Helper()
		ev.JID, ev.Timestamp = group, at
		if err := in.LiveGroupInfo(ctx, &ev); err != nil {
			t.Fatal(err)
		}
	}
	change(now.Add(-time.Hour), events.GroupInfo{Leave: []types.JID{giulia}})
	change(now.Add(time.Minute), events.GroupInfo{Join: []types.JID{luca}, Leave: []types.JID{marcoL}, Promote: []types.JID{giulia}})
	want = giulia.String() + "/" + giuliaPN.String() + "/1 " + luca.String() + "//0 " + myLID.String() + "/" + myPN.String() + "/1"
	if got := members(t, in, group); got != want {
		t.Fatalf("members after changes:\n got %s\nwant %s", got, want)
	}

	// I leave: nothing keeps the list current, so it goes.
	change(now.Add(2*time.Minute), events.GroupInfo{Leave: []types.JID{myLID}})
	if got := members(t, in, group); got != "" {
		t.Fatalf("members after I left: %s", got)
	}
	if n := one[int](t, in, `SELECT COUNT(*) FROM chats WHERE jid = ? AND members_at IS NULL`, group.String()); n != 1 {
		t.Fatal("members_at kept after I left")
	}
	// Without a list, changes add nothing.
	change(now.Add(3*time.Minute), events.GroupInfo{Join: []types.JID{luca}})
	if got := members(t, in, group); got != "" {
		t.Fatalf("a change built a list: %s", got)
	}

	// The next refresh lists only the first group: the other loses its list.
	fake.joined = []*types.GroupInfo{info(group)}
	if err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	if members(t, in, group) == "" || members(t, in, other) != "" {
		t.Fatalf("after a refresh without %s: group %q, other %q", other, members(t, in, group), members(t, in, other))
	}
	// A reingest drops every list with the chats.
	if _, err := in.Reingest(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if n := one[int](t, in, `SELECT COUNT(*) FROM group_members`); n != 0 {
		t.Fatalf("%d members after reingest", n)
	}
}

// fakeAdmin answers every group call; it never talks to WhatsApp.
type fakeAdmin struct{ calls int }

func (f *fakeAdmin) CreateGroup(context.Context, whatsmeow.ReqCreateGroup) (*types.GroupInfo, error) {
	f.calls++
	return &types.GroupInfo{}, nil
}
func (f *fakeAdmin) GetGroupInfo(context.Context, types.JID) (*types.GroupInfo, error) {
	f.calls++
	return &types.GroupInfo{}, nil
}
func (f *fakeAdmin) SetGroupTopic(context.Context, types.JID, string, string, string) error {
	f.calls++
	return nil
}
func (f *fakeAdmin) SetGroupPhoto(context.Context, types.JID, []byte) (string, error) {
	f.calls++
	return "1", nil
}
func (f *fakeAdmin) SetGroupName(context.Context, types.JID, string) error   { f.calls++; return nil }
func (f *fakeAdmin) SetGroupAnnounce(context.Context, types.JID, bool) error { f.calls++; return nil }
func (f *fakeAdmin) SetGroupLocked(context.Context, types.JID, bool) error   { f.calls++; return nil }
func (f *fakeAdmin) SetGroupJoinApprovalMode(context.Context, types.JID, bool) error {
	f.calls++
	return nil
}
func (f *fakeAdmin) SetGroupMemberAddMode(context.Context, types.JID, types.GroupMemberAddMode) error {
	f.calls++
	return nil
}
func (f *fakeAdmin) UpdateGroupParticipants(context.Context, types.JID, []types.JID, whatsmeow.ParticipantChange) ([]types.GroupParticipant, error) {
	f.calls++
	return nil, nil
}
func (f *fakeAdmin) GetGroupRequestParticipants(context.Context, types.JID) ([]types.GroupParticipantRequest, error) {
	f.calls++
	return nil, nil
}
func (f *fakeAdmin) UpdateGroupRequestParticipants(context.Context, types.JID, []types.JID, whatsmeow.ParticipantRequestChange) ([]types.GroupParticipant, error) {
	f.calls++
	return nil, nil
}
func (f *fakeAdmin) LeaveGroup(context.Context, types.JID) error { f.calls++; return nil }
func (f *fakeAdmin) GetGroupInviteLink(context.Context, types.JID, bool) (string, error) {
	f.calls++
	return "", nil
}

// Group calls go out only while paired, logged in and connected, like sends.
func TestGroupCallsNeedConnection(t *testing.T) {
	c, _ := newTestClient(t, t.TempDir())
	ctx := context.Background()
	admin := &fakeAdmin{}
	c.mu.Lock()
	c.admin = admin
	c.mu.Unlock()
	try := func() error {
		_, err := c.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: "Cena"})
		return err
	}
	if err := try(); !errors.Is(err, ErrNotSendable) {
		t.Fatalf("unpaired: %v", err)
	}
	c.mu.Lock()
	c.st.AccountPN = myPN
	c.msgr = fakeMessenger{connected: false}
	c.mu.Unlock()
	if err := try(); !errors.Is(err, ErrNotSendable) {
		t.Fatalf("disconnected: %v", err)
	}
	c.mu.Lock()
	c.msgr = fakeMessenger{connected: true}
	c.mu.Unlock()
	c.setState(StateConnected, "")
	if err := try(); err != nil || admin.calls != 1 {
		t.Fatalf("connected: %v, %d calls", err, admin.calls)
	}
}

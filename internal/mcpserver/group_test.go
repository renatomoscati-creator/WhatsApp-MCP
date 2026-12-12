package mcpserver

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"github.com/vukappa4/whatsapp-mcp/internal/people"
	"github.com/vukappa4/whatsapp-mcp/internal/wa"
)

// fakeGroupAdmin records the group calls the tools would make. It never
// talks to WhatsApp.
type fakeGroupAdmin struct {
	mu        sync.Mutex
	calls     []string // "create Cena", "topic <jid>", ...
	created   []whatsmeow.ReqCreateGroup
	createErr error
	codes     map[string]int // participant error by JID user
	groups    map[types.JID]*types.GroupInfo
	topicErr  error
	photos    [][]byte
	n         int
	errs      map[string]error // by call: "name", "announce", ...
	requests  []types.GroupParticipantRequest
	linkErr   error
}

func (f *fakeGroupAdmin) GetGroupInviteLink(_ context.Context, jid types.JID, reset bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(fmt.Sprint("link reset=", reset))
	if f.linkErr != nil {
		return "", f.linkErr
	}
	return "https://chat.whatsapp.com/" + onOff(reset, "NEW", "OLD"), nil
}

func (f *fakeGroupAdmin) UpdateGroupParticipants(_ context.Context, jid types.JID, changes []types.JID, action whatsmeow.ParticipantChange) ([]types.GroupParticipant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	var out []types.GroupParticipant
	g := f.groups[jid]
	for _, j := range changes {
		names = append(names, j.String())
		code := f.codes[j.User]
		out = append(out, types.GroupParticipant{JID: j, Error: code})
		if code != 0 || g == nil {
			continue
		}
		k := slices.IndexFunc(g.Participants, func(p types.GroupParticipant) bool { return p.JID == j })
		switch {
		case action == whatsmeow.ParticipantChangeAdd:
			g.Participants = append(g.Participants, types.GroupParticipant{JID: j, PhoneNumber: j})
		case k < 0:
		case action == whatsmeow.ParticipantChangeRemove:
			g.Participants = slices.Delete(g.Participants, k, k+1)
		default:
			g.Participants[k].IsAdmin = action == whatsmeow.ParticipantChangePromote
		}
	}
	f.record(string(action) + " " + strings.Join(names, ","))
	return out, f.errs[string(action)]
}

func (f *fakeGroupAdmin) GetGroupRequestParticipants(_ context.Context, jid types.JID) ([]types.GroupParticipantRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("requests")
	return f.requests, nil
}

func (f *fakeGroupAdmin) UpdateGroupRequestParticipants(_ context.Context, jid types.JID, changes []types.JID, action whatsmeow.ParticipantRequestChange) ([]types.GroupParticipant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	var out []types.GroupParticipant
	for _, j := range changes {
		names = append(names, j.String())
		out = append(out, types.GroupParticipant{JID: j})
	}
	f.record(string(action) + " " + strings.Join(names, ","))
	return out, nil
}

func (f *fakeGroupAdmin) LeaveGroup(_ context.Context, jid types.JID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("leave")
	if err := f.errs["leave"]; err != nil {
		return err
	}
	delete(f.groups, jid)
	return nil
}

// changes lists the calls that change something: every call but reads.
func (f *fakeGroupAdmin) changes() []string {
	var out []string
	for _, c := range f.callList() {
		if !strings.HasPrefix(c, "info ") && c != "requests" {
			out = append(out, c)
		}
	}
	return out
}

// set records a settings call and applies it to the stored group.
func (f *fakeGroupAdmin) set(call string, jid types.JID, apply func(*types.GroupInfo)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(call)
	if err := f.errs[strings.Fields(call)[0]]; err != nil {
		return err
	}
	if g := f.groups[jid]; g != nil {
		apply(g)
	}
	return nil
}

func (f *fakeGroupAdmin) SetGroupName(_ context.Context, jid types.JID, name string) error {
	return f.set("name "+name, jid, func(g *types.GroupInfo) { g.Name = name })
}
func (f *fakeGroupAdmin) SetGroupAnnounce(_ context.Context, jid types.JID, v bool) error {
	return f.set(fmt.Sprint("announce ", v), jid, func(g *types.GroupInfo) { g.IsAnnounce = v })
}
func (f *fakeGroupAdmin) SetGroupLocked(_ context.Context, jid types.JID, v bool) error {
	return f.set(fmt.Sprint("locked ", v), jid, func(g *types.GroupInfo) { g.IsLocked = v })
}
func (f *fakeGroupAdmin) SetGroupJoinApprovalMode(_ context.Context, jid types.JID, v bool) error {
	return f.set(fmt.Sprint("approval ", v), jid, func(g *types.GroupInfo) { g.IsJoinApprovalRequired = v })
}
func (f *fakeGroupAdmin) SetGroupMemberAddMode(_ context.Context, jid types.JID, m types.GroupMemberAddMode) error {
	return f.set("addmode "+string(m), jid, func(g *types.GroupInfo) { g.MemberAddMode = m })
}

// calcetto is the seeded group as WhatsApp lists it: me (admin when
// admin), Marco by his number and Luca by his LID with his number.
func (f *fakeGroupAdmin) calcetto(admin bool) types.JID {
	f.mu.Lock()
	defer f.mu.Unlock()
	jid := types.NewJID("120363000000000009", types.GroupServer)
	if f.groups == nil {
		f.groups = map[types.JID]*types.GroupInfo{}
	}
	f.groups[jid] = &types.GroupInfo{JID: jid, GroupName: types.GroupName{Name: "Calcetto"}, Participants: []types.GroupParticipant{
		{JID: meLID, LID: meLID, PhoneNumber: me, IsAdmin: admin},
		{JID: types.NewJID("393331111111", types.DefaultUserServer), PhoneNumber: types.NewJID("393331111111", types.DefaultUserServer), IsAdmin: !admin},
		{JID: lucaLID, LID: lucaLID, PhoneNumber: types.NewJID("393335555555", types.DefaultUserServer)},
	}}
	return jid
}

var lucaLID = types.NewJID("555555555555555", types.HiddenUserServer)

func (f *fakeGroupAdmin) record(c string) {
	f.calls = append(f.calls, c)
}

func (f *fakeGroupAdmin) CreateGroup(_ context.Context, req whatsmeow.ReqCreateGroup) (*types.GroupInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("create " + req.Name)
	f.created = append(f.created, req)
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.n++
	info := &types.GroupInfo{JID: types.NewJID(fmt.Sprintf("1203630000009%05d", f.n), types.GroupServer), GroupName: types.GroupName{Name: req.Name},
		Participants: []types.GroupParticipant{{JID: meLID, LID: meLID, PhoneNumber: me, IsAdmin: true, IsSuperAdmin: true}}}
	for _, j := range req.Participants {
		p := types.GroupParticipant{JID: j, Error: f.codes[j.User]}
		if j.Server == types.DefaultUserServer {
			p.PhoneNumber = j
		} else {
			p.LID = j
		}
		info.Participants = append(info.Participants, p)
	}
	if f.groups == nil {
		f.groups = map[types.JID]*types.GroupInfo{}
	}
	f.groups[info.JID] = info
	return info, nil
}

func (f *fakeGroupAdmin) GetGroupInfo(_ context.Context, jid types.JID) (*types.GroupInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("info " + jid.User)
	if g, ok := f.groups[jid]; ok {
		return g, nil
	}
	return nil, fmt.Errorf("x: %w", whatsmeow.ErrNotInGroup)
}

func (f *fakeGroupAdmin) SetGroupTopic(_ context.Context, jid types.JID, _, topic string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("topic " + topic)
	return f.topicErr
}

func (f *fakeGroupAdmin) SetGroupPhoto(_ context.Context, jid types.JID, jpeg []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("photo")
	f.photos = append(f.photos, jpeg)
	return nil
}

func (f *fakeGroupAdmin) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// groupEnv is a send environment with the group API faked, a clock the test
// moves; its client leaves the gate's receipts (gateReceipts).
type groupEnv struct {
	*sendEnv
	groups *fakeGroupAdmin
	clock  time.Time
}

func newGroupEnv(t *testing.T) *groupEnv {
	t.Helper()
	g := &groupEnv{groups: &fakeGroupAdmin{codes: map[string]int{}}, clock: t0.Add(5 * time.Hour)}
	g.sendEnv = newSendEnvWith(t, func(e *sendEnv) {
		e.srv.Groups = g.groups
		e.srv.Now = func() time.Time { return g.clock }
	})
	// Both Marcos are people this account has written to.
	g.wrote(t, "A2", true)
	g.wrote(t, "B1", true)
	return g
}

// wrote sets whether the message waID was sent by this account.
func (g *groupEnv) wrote(t *testing.T, waID string, fromMe bool) {
	t.Helper()
	if _, err := g.db.ExecContext(context.Background(), `UPDATE messages SET from_me = ? WHERE wa_id = ?`, fromMe, waID); err != nil {
		t.Fatal(err)
	}
}

// saved stores a saved contact with no chat yet, on WhatsApp.
func (g *groupEnv) saved(t *testing.T, digits, name string) string {
	t.Helper()
	ctx := context.Background()
	id, err := people.Resolve(ctx, g.db, types.NewJID(digits, types.DefaultUserServer))
	if err != nil {
		t.Fatal(err)
	}
	if err := people.SetNames(ctx, g.db, id, people.Names{FullName: name}); err != nil {
		t.Fatal(err)
	}
	g.fake.onWA[digits] = true
	return personID(id)
}

// photo writes a PNG in the user's Pictures folder.
func (g *groupEnv) photo(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(g.home, dir, "gruppo.png")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 900, 600)))
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustContain(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Fatalf("want %q in:\n%s", w, text)
		}
	}
}

// A group with known people, a description and a photo: one creation with
// their JIDs, then the description and the photo; the chat is stored with
// its name, description and members.
func TestGroupCreate(t *testing.T) {
	g := newGroupEnv(t)
	marcoChat := g.id(t, "c_", `SELECT chat_id FROM messages WHERE wa_id = 'A2'`)
	giulia := g.saved(t, "393334444444", "Giulia Verdi")
	text, isErr := call(t, g.cs, toolGroupCreate, map[string]any{"name": "Cena", "description": "venerdì alle 20",
		"participants": []string{marcoChat, "+39 333 222 2222", "Giulia Verdi"}, "path": g.photo(t, "Pictures")})
	if isErr {
		t.Fatal(text)
	}
	chat := g.id(t, "c_", `SELECT id FROM chats WHERE name = 'Cena'`)
	mustContain(t, text, "Created group ", "Cena", " as "+chat+". 3 of 3 added:", giulia+" Giulia Verdi (+39 333 444 4444): added",
		"Description set.", "Photo set from ")
	if calls := g.groups.callList(); strings.Join(calls, "|") != "create Cena|topic venerdì alle 20|photo" {
		t.Fatalf("calls = %v", calls)
	}
	req := g.groups.created[0]
	if len(req.Participants) != 3 || req.Participants[1].User != "393332222222" || req.Participants[2].User != "393334444444" {
		t.Fatalf("participants = %v", req.Participants)
	}
	if cfg, format, err := image.DecodeConfig(bytes.NewReader(g.groups.photos[0])); err != nil || format != "jpeg" || cfg.Width != cfg.Height {
		t.Fatalf("photo is %s %dx%d: %v", format, cfg.Width, cfg.Height, err)
	}
	if got := g.one(t, `SELECT description || '|' || (SELECT COUNT(*) FROM group_members m WHERE m.chat_id = chats.id) FROM chats WHERE name = 'Cena'`); got != "venerdì alle 20|4" {
		t.Fatalf("stored group = %q", got)
	}
	read, _ := call(t, g.cs, toolReadChat, map[string]any{"chat": chat})
	mustContain(t, read, "Members (4, you admin): admins me; ", giulia+" Giulia Verdi")
}

// Everything that can be refused is refused before any call to WhatsApp.
func TestGroupCreateRefusedBeforeWhatsApp(t *testing.T) {
	g := newGroupEnv(t)
	marco := g.id(t, "p_", `SELECT person_id FROM jids WHERE jid = '393331111111@s.whatsapp.net'`)
	many := make([]string, maxGroupPeople+1)
	for i := range many {
		many[i] = fmt.Sprintf("+39 333 900 %04d", i)
	}
	group := g.id(t, "c_", `SELECT id FROM chats WHERE kind = 'group'`)
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"name": "Cena", "participants": many}, "21 people named: at most 20 per call"},
		{map[string]any{"name": "Cena", "participants": []string{"Marco"}}, `Not created: "Marco": "Marco" names 2 recipients`},
		{map[string]any{"name": "Cena", "participants": []string{marco, "+39 333 111 1111"}}, "are the same person"},
		{map[string]any{"name": "Cena", "participants": []string{group}}, "is a group: name people"},
		{map[string]any{"name": "Cena", "participants": []string{marco}, "path": g.photo(t, "Projects")}, "outside the folders files may be sent from"},
		{map[string]any{"name": "Cena", "participants": []string{"+39 333 555 0000"}}, "Not created: nobody could be added.\n- +39 333 555 0000: " + notKnown},
		{map[string]any{"name": strings.Repeat("x", maxGroupName+1), "participants": []string{marco}}, "at most 100"},
	}
	for _, c := range cases {
		text, isErr := call(t, g.cs, toolGroupCreate, c.args)
		if !isErr {
			t.Fatalf("not refused:\n%s", text)
		}
		mustContain(t, text, c.want)
	}
	g.status.set(wa.StateDisconnected, "")
	text, _ := call(t, g.cs, toolGroupCreate, map[string]any{"name": "Cena", "participants": []string{marco}})
	mustContain(t, text, "Not created: WhatsApp is disconnected since", "Nothing was queued")
	if calls := g.groups.callList(); len(calls) != 0 {
		t.Fatalf("WhatsApp called: %v", calls)
	}
}

// WhatsApp's answer per person: privacy refusals and recent leavers get the
// invite link, and strangers are left out before the call.
func TestGroupCreateOutcomes(t *testing.T) {
	g := newGroupEnv(t)
	g.groups.codes["393331111111"] = 403
	g.groups.codes["393332222222"] = 408
	text, isErr := call(t, g.cs, toolGroupCreate, map[string]any{"name": "Cena",
		"participants": []string{"+39 333 111 1111", "+39 333 222 2222", "+39 333 555 0000"}})
	if isErr {
		t.Fatal(text)
	}
	mustContain(t, text, "0 of 3 added:",
		"(+39 333 111 1111): not added: their privacy settings let only their contacts add them; offer to send them the invite link (whatsapp_group_invite)",
		"(+39 333 222 2222): not added: they left this group recently; send them the invite link (whatsapp_group_invite)",
		"- +39 333 555 0000: "+notKnown)
	if req := g.groups.created[0]; len(req.Participants) != 2 {
		t.Fatalf("a stranger was asked for: %v", req.Participants)
	}
	// Only me is a member.
	if got := g.one(t, `SELECT COUNT(*) FROM group_members m JOIN chats c ON c.id = m.chat_id WHERE c.name = 'Cena'`); got != "1" {
		t.Fatalf("%s members stored", got)
	}
}

// One idempotency key creates one group; creations are limited to one
// every 10 minutes and three a day.
func TestGroupCreateIdempotencyAndQuota(t *testing.T) {
	g := newGroupEnv(t)
	args := map[string]any{"name": "Cena", "participants": []string{"+39 333 111 1111"}, "idempotency_key": "cena-1"}
	first, isErr := call(t, g.cs, toolGroupCreate, args)
	if isErr {
		t.Fatal(first)
	}
	again, isErr := call(t, g.cs, toolGroupCreate, args)
	if isErr || len(g.groups.created) != 1 || !strings.Contains(again, "Not created again") || !strings.Contains(again, first) {
		t.Fatalf("retry:\n%s", again)
	}
	other := map[string]any{"name": "Pranzo", "participants": []string{"+39 333 111 1111"}, "idempotency_key": "cena-1"}
	if text, _ := call(t, g.cs, toolGroupCreate, other); !strings.Contains(text, "already used") || !strings.Contains(text, "a different group") {
		t.Fatalf("reused key:\n%s", text)
	}
	plain := map[string]any{"name": "Pranzo", "participants": []string{"+39 333 111 1111"}}
	text, isErr := call(t, g.cs, toolGroupCreate, plain)
	if !isErr || !strings.Contains(text, "at most one every 10 minutes") {
		t.Fatalf("second within 10 minutes:\n%s", text)
	}
	for i := 1; i <= 2; i++ {
		g.clock = g.clock.Add(11 * time.Minute)
		if text, isErr := call(t, g.cs, toolGroupCreate, plain); isErr {
			t.Fatalf("creation %d:\n%s", i+1, text)
		}
	}
	g.clock = g.clock.Add(11 * time.Minute)
	if text, isErr := call(t, g.cs, toolGroupCreate, plain); !isErr || !strings.Contains(text, "3 groups created today already") {
		t.Fatalf("fourth today:\n%s", text)
	}
	g.clock = g.clock.Add(24 * time.Hour)
	if text, isErr := call(t, g.cs, toolGroupCreate, plain); isErr {
		t.Fatalf("next day:\n%s", text)
	}
	if n := len(g.groups.created); n != 4 {
		t.Fatalf("%d creations", n)
	}
}

// A creation WhatsApp did not confirm may exist: the key never creates
// again. A rate limit and a failed follow-up are reported as such.
func TestGroupCreateFailures(t *testing.T) {
	g := newGroupEnv(t)
	g.groups.createErr = fmt.Errorf("x: %w", whatsmeow.ErrIQTimedOut)
	args := map[string]any{"name": "Cena", "participants": []string{"+39 333 111 1111"}, "idempotency_key": "k"}
	text, isErr := call(t, g.cs, toolGroupCreate, args)
	if !isErr || !strings.Contains(text, "The group may exist: check with whatsapp_list_chats") {
		t.Fatalf("timeout:\n%s", text)
	}
	g.groups.createErr = nil
	text, isErr = call(t, g.cs, toolGroupCreate, args)
	if !isErr || !strings.Contains(text, "did not confirm that creation") || len(g.groups.created) != 1 {
		t.Fatalf("retry after timeout:\n%s", text)
	}

	g.clock = g.clock.Add(time.Hour)
	g.groups.createErr = fmt.Errorf("x: %w", whatsmeow.ErrIQRateOverLimit)
	if text, _ := call(t, g.cs, toolGroupCreate, map[string]any{"name": "Cena", "participants": []string{"+39 333 111 1111"}}); !strings.Contains(text, "rate-limiting this account") {
		t.Fatalf("rate limit:\n%s", text)
	}
	g.groups.createErr = nil
	g.groups.topicErr = fmt.Errorf("x: %w", whatsmeow.ErrIQNotAuthorized)
	text, isErr = call(t, g.cs, toolGroupCreate, map[string]any{"name": "Cena", "participants": []string{"+39 333 111 1111"}, "description": "x"})
	if isErr || !strings.Contains(text, "1 of 1 added") || !strings.Contains(text, "The description was not set") {
		t.Fatalf("failed description:\n%s", text)
	}
}

// The group tools act on the account and reach WhatsApp; the ones that
// can remove people or revoke a link say they are destructive.
func TestGroupToolAnnotations(t *testing.T) {
	g := newGroupEnv(t)
	tools, err := g.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{toolGroupCreate: false, toolGroupUpdate: false, toolGroupMembers: true, toolGroupInvite: true}
	for _, tl := range tools.Tools {
		destructive, ok := want[tl.Name]
		if !ok {
			continue
		}
		delete(want, tl.Name)
		a := tl.Annotations
		if a == nil || a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint != destructive || a.OpenWorldHint == nil || !*a.OpenWorldHint {
			t.Errorf("%s annotations = %+v", tl.Name, a)
		}
		if n := strings.Count(tl.Description, ". "); n > 3 {
			t.Errorf("%s description has %d sentences", tl.Name, n+1)
		}
	}
	if len(want) != 0 {
		t.Errorf("not registered: %v", want)
	}
}

// An admin changes name, description and settings in a fixed order, one
// call each; the stored chat follows.
func TestGroupUpdate(t *testing.T) {
	g := newGroupEnv(t)
	g.groups.calcetto(true)
	text, isErr := call(t, g.cs, toolGroupUpdate, map[string]any{"chat": "Calcetto", "member_add_mode": "admins", "announce": true,
		"description": "", "name": "Calcetto 2", "join_approval": false})
	if isErr {
		t.Fatal(text)
	}
	mustContain(t, text, "5 of 5 changes made:", "- name: set to ", "- description: removed", "- announce: on: only admins send messages",
		"- join_approval: off: anyone with the link joins", "- member_add_mode: only admins add members")
	want := "info 120363000000000009|name Calcetto 2|topic |announce true|approval false|addmode admin_add"
	if calls := strings.Join(g.groups.callList(), "|"); calls != want {
		t.Fatalf("calls:\n got %s\nwant %s", calls, want)
	}
	if got := g.one(t, `SELECT name || '|' || description || '|' || members_at FROM chats WHERE kind = 'group'`); !strings.HasPrefix(got, "Calcetto 2||") {
		t.Fatalf("stored group = %q", got)
	}
}

// Refusals come before any change: nothing to change, a chat that is not a
// group, a group I am not in, settings or a locked group's info without
// admin. A member who is not an admin renames an unlocked group.
func TestGroupUpdateRefusals(t *testing.T) {
	g := newGroupEnv(t)
	jid := g.groups.calcetto(false)
	marcoChat := g.id(t, "c_", `SELECT chat_id FROM messages WHERE wa_id = 'A2'`)
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"chat": "Calcetto"}, "nothing to change"},
		{map[string]any{"chat": marcoChat, "name": "x"}, "is a dm chat, not a group"},
		{map[string]any{"chat": "Calcetto", "announce": true}, "you are not an admin of group"},
		{map[string]any{"chat": "Calcetto", "member_add_mode": "everyone"}, "member_add_mode"},
	} {
		if text, isErr := call(t, g.cs, toolGroupUpdate, c.args); !isErr || !strings.Contains(text, c.want) {
			t.Fatalf("%v: %v\n%s", c.args, isErr, text)
		}
	}
	if text, isErr := call(t, g.cs, toolGroupUpdate, map[string]any{"chat": "Calcetto", "name": "Calcetto 2"}); isErr {
		t.Fatalf("member renames an unlocked group:\n%s", text)
	}
	g.groups.groups[jid].IsLocked = true
	group := g.id(t, "c_", `SELECT id FROM chats WHERE kind = 'group'`)
	if text, _ := call(t, g.cs, toolGroupUpdate, map[string]any{"chat": group, "name": "Calcetto 3"}); !strings.Contains(text, "only admins can change its name while it is locked") {
		t.Fatalf("locked:\n%s", text)
	}
	for _, c := range g.groups.callList() {
		if !strings.HasPrefix(c, "info ") && c != "name Calcetto 2" {
			t.Fatalf("calls = %v", g.groups.callList())
		}
	}
	delete(g.groups.groups, jid)
	if text, _ := call(t, g.cs, toolGroupUpdate, map[string]any{"chat": group, "name": "x"}); !strings.Contains(text, "you are not in group") {
		t.Fatalf("left:\n%s", text)
	}
}

// A rate limit stops the changes after it; another failure only its own.
func TestGroupUpdateStopsOnRateLimit(t *testing.T) {
	g := newGroupEnv(t)
	g.groups.calcetto(true)
	g.groups.errs = map[string]error{"name": fmt.Errorf("x: %w", whatsmeow.ErrIQNotAcceptable), "announce": fmt.Errorf("x: %w", whatsmeow.ErrIQRateOverLimit)}
	text, isErr := call(t, g.cs, toolGroupUpdate, map[string]any{"chat": "Calcetto", "name": "x", "description": "d", "announce": true, "locked": true})
	if isErr {
		t.Fatal(text)
	}
	mustContain(t, text, "1 of 4 changes made", "- name: not changed: x: ", "- description: set", "- announce: not changed: WhatsApp is rate-limiting", "- locked: not tried")
	if calls := g.groups.callList(); len(calls) != 4 {
		t.Fatalf("calls = %v", calls)
	}
}

// A step WhatsApp may have carried out makes the header unconfirmed,
// whether or not an earlier step was made: never "Not changed".
func TestGroupUpdateUnconfirmedHeader(t *testing.T) {
	g := newGroupEnv(t)
	g.groups.calcetto(true)
	lost := &whatsmeow.DisconnectedError{Action: "set group name"}
	g.groups.errs = map[string]error{"name": lost}
	text, isErr := call(t, g.cs, toolGroupUpdate, map[string]any{"chat": "Calcetto", "name": "x", "description": "d"})
	if !isErr || strings.Contains(text, "Not changed") {
		t.Fatalf("first step unconfirmed: %v\n%s", isErr, text)
	}
	mustContain(t, text, "Not confirmed: ", "0 of 2 changes made and one more may have been", "- name: not confirmed", "- description: not tried")
	g.groups.errs = nil
	g.groups.topicErr = lost
	text, isErr = call(t, g.cs, toolGroupUpdate, map[string]any{"chat": "Calcetto", "name": "y", "description": "d"})
	if isErr || strings.HasPrefix(text, "Changed") {
		t.Fatalf("second step unconfirmed: %v\n%s", isErr, text)
	}
	mustContain(t, text, "Not confirmed: ", "1 of 2 changes made and one more may have been", "- name: set to ", "- description: not confirmed")
}

// Remove, promote and demote act on a member under the JID the group lists
// them by: in a group of LIDs, the LID, even when named by number.
func TestGroupMembersChange(t *testing.T) {
	g := newGroupEnv(t)
	g.groups.calcetto(true)
	marco := g.id(t, "p_", `SELECT person_id FROM jids WHERE jid = '393331111111@s.whatsapp.net'`)
	text, isErr := call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "remove", "people": []string{"+39 333 555 5555", "+39 333 999 0000"}})
	if isErr {
		t.Fatal(text)
	}
	mustContain(t, text, "Changed group ", ": 1 of 2 removed:", "- +39 333 555 5555: removed", "- +39 333 999 0000: not a member")
	if got := g.one(t, `SELECT COUNT(*) FROM group_members m JOIN chats c ON c.id = m.chat_id WHERE c.name = 'Calcetto'`); got != "2" {
		t.Fatalf("%s members stored after the removal", got)
	}
	text, _ = call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "promote", "people": []string{marco}})
	mustContain(t, text, "1 of 1 made admin", marco+" ")
	text, isErr = call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "promote", "people": []string{marco}})
	if !isErr || !strings.Contains(text, ": already an admin") {
		t.Fatalf("promote an admin:\n%s", text)
	}
	text, _ = call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "demote", "people": []string{marco}})
	mustContain(t, text, "1 of 1 no longer admin")
	want := "remove 555555555555555@lid|promote 393331111111@s.whatsapp.net|demote 393331111111@s.whatsapp.net"
	if got := strings.Join(g.groups.changes(), "|"); got != want {
		t.Fatalf("changes:\n got %s\nwant %s", got, want)
	}
}

// Adding needs admin unless every member may add, takes only people the
// user knows, and words WhatsApp's answer per person.
func TestGroupMembersAdd(t *testing.T) {
	g := newGroupEnv(t)
	jid := g.groups.calcetto(false)
	args := map[string]any{"chat": "Calcetto", "action": "add", "people": []string{"+39 333 222 2222", "+39 333 555 0000"}}
	if text, isErr := call(t, g.cs, toolGroupMembers, args); !isErr || !strings.Contains(text, "only admins can add members") {
		t.Fatalf("not admin:\n%s", text)
	}
	g.groups.groups[jid].MemberAddMode = types.GroupMemberAddModeAllMember
	g.groups.codes["393332222222"] = 403
	text, isErr := call(t, g.cs, toolGroupMembers, args)
	if isErr {
		t.Fatal(text)
	}
	mustContain(t, text, "0 of 2 added:", "(+39 333 222 2222): not added: their privacy settings", "- +39 333 555 0000: "+notKnown)
	if got := strings.Join(g.groups.changes(), "|"); got != "add 393332222222@s.whatsapp.net" {
		t.Fatalf("changes = %s", got)
	}
}

// Join requests: listed as people, approved or rejected only when pending.
func TestGroupMembersRequests(t *testing.T) {
	g := newGroupEnv(t)
	g.groups.calcetto(true)
	asker := types.NewJID("393336666666", types.DefaultUserServer)
	g.groups.requests = []types.GroupParticipantRequest{{JID: asker, RequestedAt: t0.Add(time.Hour)}}
	text, isErr := call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "requests"})
	if isErr {
		t.Fatal(text)
	}
	mustContain(t, text, "1 pending request to join group ", "- +39 333 666 6666, asked 12 Oct 11:00")
	text, isErr = call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "approve", "people": []string{"+39 333 666 6666", "+39 333 111 1111"}})
	if isErr {
		t.Fatal(text)
	}
	mustContain(t, text, "1 of 2 approved:", "- +39 333 666 6666: approved", "(+39 333 111 1111): no pending request to join")
	if got := strings.Join(g.groups.changes(), "|"); got != "approve 393336666666@s.whatsapp.net" {
		t.Fatalf("changes = %s", got)
	}
	if text, isErr := call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "requests", "people": []string{"x"}}); !isErr || !strings.Contains(text, "takes no people") {
		t.Fatalf("requests with people:\n%s", text)
	}
}

// Leaving needs no admin; the stored member list goes. Every other action
// of a member who is not an admin is refused before any change.
func TestGroupMembersLeaveAndRefusals(t *testing.T) {
	g := newGroupEnv(t)
	g.groups.calcetto(false)
	for _, a := range []string{"remove", "promote", "demote", "approve", "reject"} {
		text, isErr := call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": a, "people": []string{"+39 333 111 1111"}})
		if !isErr || !strings.Contains(text, "you are not an admin of group") {
			t.Fatalf("%s:\n%s", a, text)
		}
	}
	if text, isErr := call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "requests"}); !isErr || !strings.Contains(text, "only admins can see requests") {
		t.Fatalf("requests:\n%s", text)
	}
	if text, isErr := call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "remove", "people": []string{"Marco"}}); !isErr || !strings.Contains(text, "names 2 recipients") {
		t.Fatalf("ambiguous:\n%s", text)
	}
	g.status.set(wa.StateDisconnected, "")
	if text, _ := call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "leave"}); !strings.Contains(text, "WhatsApp is disconnected") {
		t.Fatalf("disconnected:\n%s", text)
	}
	if c := g.groups.changes(); len(c) != 0 {
		t.Fatalf("changes = %v", c)
	}
	g.status.set(wa.StateConnected, "")
	text, isErr := call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "leave"})
	if isErr || !strings.Contains(text, "Left group ") {
		t.Fatalf("leave:\n%s", text)
	}
	if got := g.one(t, `SELECT COALESCE(members_at, 'none') || '|' || (SELECT COUNT(*) FROM group_members) FROM chats WHERE kind = 'group'`); got != "none|0" {
		t.Fatalf("after leaving: %s", got)
	}
}

// The link is read or reset with one call each; WhatsApp's refusals are
// worded as not admin and not in the group.
func TestGroupInvite(t *testing.T) {
	g := newGroupEnv(t)
	text, isErr := call(t, g.cs, toolGroupInvite, map[string]any{"chat": "Calcetto", "action": "get"})
	if isErr || !strings.Contains(text, "Invite link of group ") || !strings.Contains(text, ": https://chat.whatsapp.com/OLD") {
		t.Fatalf("get:\n%s", text)
	}
	text, isErr = call(t, g.cs, toolGroupInvite, map[string]any{"chat": "Calcetto", "action": "reset"})
	if isErr || !strings.Contains(text, "New invite link of group ") || !strings.Contains(text, "https://chat.whatsapp.com/NEW\nThe old link no longer works.") {
		t.Fatalf("reset:\n%s", text)
	}
	if got := strings.Join(g.groups.callList(), "|"); got != "link reset=false|link reset=true" {
		t.Fatalf("calls = %s", got)
	}
	g.groups.linkErr = fmt.Errorf("x: %w", whatsmeow.ErrGroupInviteLinkUnauthorized)
	if text, _ := call(t, g.cs, toolGroupInvite, map[string]any{"chat": "Calcetto", "action": "reset"}); !strings.Contains(text, "Not reset: you are not an admin of group") {
		t.Fatalf("not admin:\n%s", text)
	}
	g.groups.linkErr = fmt.Errorf("x: %w", whatsmeow.ErrNotInGroup)
	if text, _ := call(t, g.cs, toolGroupInvite, map[string]any{"chat": "Calcetto", "action": "get"}); !strings.Contains(text, "No link: you are not in group") {
		t.Fatalf("not in group:\n%s", text)
	}
	marcoChat := g.id(t, "c_", `SELECT chat_id FROM messages WHERE wa_id = 'A2'`)
	if text, _ := call(t, g.cs, toolGroupInvite, map[string]any{"chat": marcoChat, "action": "get"}); !strings.Contains(text, "not a group") {
		t.Fatalf("dm:\n%s", text)
	}
	g.status.set(wa.StateDisconnected, "")
	if text, _ := call(t, g.cs, toolGroupInvite, map[string]any{"chat": "Calcetto", "action": "get"}); !strings.Contains(text, "No link: WhatsApp is disconnected") {
		t.Fatalf("disconnected:\n%s", text)
	}
	if n := len(g.groups.callList()); n != 4 {
		t.Fatalf("%d calls", n)
	}
}

// Someone who only wrote in is no one the user knows: a stranger can
// message first. Writing to them, or saving them, makes them known.
func TestGroupCreateNeedsAMessageSent(t *testing.T) {
	g := newGroupEnv(t)
	g.wrote(t, "A2", false)
	args := map[string]any{"name": "Cena", "participants": []string{"+39 333 111 1111"}}
	text, isErr := call(t, g.cs, toolGroupCreate, args)
	if !isErr || !strings.Contains(text, "Not created: nobody could be added.") || !strings.Contains(text, notKnown) {
		t.Fatalf("incoming only:\n%s", text)
	}
	marco := g.id(t, "p_", `SELECT person_id FROM jids WHERE jid = '393331111111@s.whatsapp.net'`)
	id, _ := strconv.ParseInt(strings.TrimPrefix(marco, "p_"), 10, 64)
	if err := people.SetNames(context.Background(), g.db, id, people.Names{FullName: "Marco Rossi"}); err != nil {
		t.Fatal(err)
	}
	if text, isErr := call(t, g.cs, toolGroupCreate, args); isErr || !strings.Contains(text, "1 of 1 added") {
		t.Fatalf("saved:\n%s", text)
	}
}

// A failure after the request may have reached WhatsApp (a disconnection,
// an answer that cannot be parsed) is not a refusal: the creation counts,
// the key never creates again, and the result says to check first.
func TestGroupCallsUnconfirmed(t *testing.T) {
	for _, cause := range []error{&whatsmeow.DisconnectedError{Action: "iq"}, &whatsmeow.ElementMissingError{Tag: "group", In: "response to create group query"}} {
		g := newGroupEnv(t)
		g.groups.createErr = fmt.Errorf("x: %w", cause)
		args := map[string]any{"name": "Cena", "participants": []string{"+39 333 111 1111"}, "idempotency_key": "k"}
		text, isErr := call(t, g.cs, toolGroupCreate, args)
		if !isErr || !strings.Contains(text, "The group may exist: check with whatsapp_list_chats") {
			t.Fatalf("%T:\n%s", cause, text)
		}
		g.groups.createErr = nil
		if text, _ := call(t, g.cs, toolGroupCreate, args); !strings.Contains(text, "did not confirm that creation") {
			t.Fatalf("%T, retry with the key:\n%s", cause, text)
		}
		plain := map[string]any{"name": "Pranzo", "participants": []string{"+39 333 111 1111"}}
		if text, _ := call(t, g.cs, toolGroupCreate, plain); !strings.Contains(text, "at most one every 10 minutes") {
			t.Fatalf("%T, quota not counted:\n%s", cause, text)
		}
		if n := len(g.groups.created); n != 1 {
			t.Fatalf("%T: %d creations", cause, n)
		}

		g.groups.calcetto(true)
		g.groups.errs = map[string]error{"remove": fmt.Errorf("x: %w", cause), "leave": fmt.Errorf("x: %w", cause)}
		text, _ = call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "remove", "people": []string{"+39 333 111 1111"}})
		if !strings.Contains(text, "WhatsApp did not confirm the change") || !strings.Contains(text, "it may have happened") {
			t.Fatalf("%T, remove:\n%s", cause, text)
		}
		text, _ = call(t, g.cs, toolGroupMembers, map[string]any{"chat": "Calcetto", "action": "leave"})
		if !strings.Contains(text, "you may have left group ") {
			t.Fatalf("%T, leave:\n%s", cause, text)
		}
	}
}

// Only a failure raised before sending, or an answer WhatsApp gave with an
// error code, is definite.
func TestMayHaveActed(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{fmt.Errorf("x: %w", wa.ErrNotSendable), false},
		{fmt.Errorf("x: %w", whatsmeow.ErrIQRateOverLimit), false},
		{fmt.Errorf("x: %w", &whatsmeow.IQError{Code: 403, Text: "forbidden"}), false},
		{&whatsmeow.IQError{RawNode: nil}, true},
		{fmt.Errorf("x: %w", whatsmeow.ErrIQTimedOut), true},
		{whatsmeow.ErrNotConnected, true},
		{&whatsmeow.DisconnectedError{}, true},
		{&whatsmeow.ElementMissingError{}, true},
		{context.DeadlineExceeded, true},
	} {
		if got := mayHaveActed(c.err); got != c.want {
			t.Errorf("mayHaveActed(%v) = %v", c.err, got)
		}
	}
}

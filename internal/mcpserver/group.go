package mcpserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"github.com/vukappa4/whatsapp-mcp/internal/outgoing"
	"github.com/vukappa4/whatsapp-mcp/internal/pacing"
	"github.com/vukappa4/whatsapp-mcp/internal/people"
	"github.com/vukappa4/whatsapp-mcp/internal/store"
	"github.com/vukappa4/whatsapp-mcp/internal/wa"
)

// GroupAdmin is what the group tools need from the linked device. *wa.Client
// implements it; tests use a fake that never touches WhatsApp.
type GroupAdmin interface {
	CreateGroup(ctx context.Context, req whatsmeow.ReqCreateGroup) (*types.GroupInfo, error)
	GetGroupInfo(ctx context.Context, jid types.JID) (*types.GroupInfo, error)
	// SetGroupTopic sets the description; previousID is the current one's id.
	SetGroupTopic(ctx context.Context, jid types.JID, previousID, topic string) error
	SetGroupPhoto(ctx context.Context, jid types.JID, jpeg []byte) error
	SetGroupName(ctx context.Context, jid types.JID, name string) error
	SetGroupAnnounce(ctx context.Context, jid types.JID, announce bool) error
	SetGroupLocked(ctx context.Context, jid types.JID, locked bool) error
	SetGroupJoinApprovalMode(ctx context.Context, jid types.JID, on bool) error
	SetGroupMemberAddMode(ctx context.Context, jid types.JID, mode types.GroupMemberAddMode) error
	UpdateGroupParticipants(ctx context.Context, jid types.JID, changes []types.JID, action whatsmeow.ParticipantChange) ([]types.GroupParticipant, error)
	GetGroupRequestParticipants(ctx context.Context, jid types.JID) ([]types.GroupParticipantRequest, error)
	UpdateGroupRequestParticipants(ctx context.Context, jid types.JID, changes []types.JID, action whatsmeow.ParticipantRequestChange) ([]types.GroupParticipant, error)
	LeaveGroup(ctx context.Context, jid types.JID) error
	GetGroupInviteLink(ctx context.Context, jid types.JID, reset bool) (string, error)
}

const (
	toolGroupCreate  = "whatsapp_group_create"
	toolGroupUpdate  = "whatsapp_group_update"
	toolGroupMembers = "whatsapp_group_members"
	toolGroupInvite  = "whatsapp_group_invite"
)

// Group limits, each in one place so it can change alone.
const (
	maxGroupPeople      = 20               // people one call adds or changes
	groupCreateEvery    = 10 * time.Minute // at most one group created per this
	groupCreatesPerDay  = 3                // groups created per day (Europe/Rome)
	maxGroupName        = 100              // runes
	maxGroupDescription = 2048             // runes
)

func groupAnnotations(title string, destructive bool) *mcp.ToolAnnotations {
	t := true
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: false, DestructiveHint: &destructive, IdempotentHint: false, OpenWorldHint: &t}
}

const peopleHelp = "p_N, c_N of their chat, a phone number or an exact name"

func (s *Server) addGroupTools(srv *mcp.Server) {
	addTool(srv, &mcp.Tool{
		Name: toolGroupCreate,
		Description: fmt.Sprintf("Create a WhatsApp group, only when the user asks, with up to %d people they know: saved contacts or "+
			"people they have written to. Returns the new c_N and who was added; offer whatsapp_group_invite's link to anyone "+
			"refused. At most 1 group every 10 minutes and %d a day.", maxGroupPeople, groupCreatesPerDay),
		InputSchema: schemaFor[groupCreateIn](nil),
		Annotations: groupAnnotations("Create a WhatsApp group", false),
	}, s.groupCreate)

	addTool(srv, &mcp.Tool{
		Name: toolGroupUpdate,
		Description: "Change a group's name, description, photo or settings, only when the user asks. Settings need admin; " +
			"name, description and photo need admin only in a locked group.",
		InputSchema: schemaFor[groupUpdateIn](map[string][]any{"member_add_mode": {"admins", "all"}}),
		Annotations: groupAnnotations("Change a WhatsApp group", false),
	}, s.groupUpdate)

	addTool(srv, &mcp.Tool{
		Name: toolGroupMembers,
		Description: fmt.Sprintf("Manage a group's members, only when the user asks: add up to %d people they know (saved or written to), "+
			"remove, promote or demote members, list, approve or reject requests to join, or leave. "+
			"Every action but leave needs admin; add does not when the group lets every member add.", maxGroupPeople),
		InputSchema: schemaFor[groupMembersIn](map[string][]any{"action": memberActionNames()}),
		Annotations: groupAnnotations("Manage WhatsApp group members", true),
	}, s.groupMembers)

	addTool(srv, &mcp.Tool{
		Name: toolGroupInvite,
		Description: "Get a group's invite link, or reset it so the old link stops working, only when the user asks. Needs admin. " +
			"The user can send the link to people a group tool could not add.",
		InputSchema: schemaFor[groupInviteIn](map[string][]any{"action": {"get", "reset"}}),
		Annotations: groupAnnotations("WhatsApp group invite link", true),
	}, s.groupInvite)
}

// groupBlocked explains why no group change can be made now, starting with
// not ("Not created"); "" when the device is connected.
func (s *Server) groupBlocked(not string) string {
	if s.Groups == nil {
		return not + ": this process has no WhatsApp client (group changes need the running daemon)."
	}
	if msg := s.sendBlocked(); msg != "" {
		return strings.Replace(msg, "Not sent", not, 1)
	}
	return ""
}

// ---- people ----

// refusal is a person a group tool leaves out, and why.
type refusal struct{ who, why string }

// notKnown is why a person who is neither saved nor someone the user wrote
// with is not added: adding strangers raises WhatsApp's ban risk.
const notKnown = "not added: neither saved in the address book nor someone you have written to; send them the invite link (whatsapp_group_invite) if the user wants them in"

// who renders a resolved person for a group result.
func (w wrapper) who(r *recipient) string {
	if r.person == nil {
		return people.FormatPhone("+" + r.jid.User)
	}
	return personID(r.person.ID) + " " + w.label(r.person)
}

// resolvePeople resolves the people a group tool names, all of them before
// any call to WhatsApp: an id, number or name it cannot resolve to exactly
// one person, a group, me or a person named twice refuses the call (msg);
// me says what to do instead of naming me.
func (s *Server) resolvePeople(ctx context.Context, args []string, me string) ([]*recipient, string, error) {
	if len(args) == 0 {
		return nil, "name at least one person: " + peopleHelp, nil
	}
	if len(args) > maxGroupPeople {
		return nil, fmt.Sprintf("%d people named: at most %d per call", len(args), maxGroupPeople), nil
	}
	var out []*recipient
	seen := map[types.JID]string{}
	for _, a := range args {
		r, msg, err := s.resolveRecipient(ctx, a)
		if err != nil {
			return nil, "", err
		}
		if msg != "" {
			msg = strings.TrimPrefix(strings.TrimPrefix(msg, "Not sent: "), "to is required: ")
			return nil, fmt.Sprintf("%q: %s", a, strings.ReplaceAll(msg, "with to set to ", "with ")), nil
		}
		switch {
		case r.kind == "group":
			return nil, fmt.Sprintf("%q is a group: name people", a), nil
		case r.person != nil && r.person.IsMe:
			return nil, fmt.Sprintf("%q is you: %s", a, me), nil
		}
		if prev, dup := seen[r.jid]; dup {
			return nil, fmt.Sprintf("%q and %q are the same person: name each once", prev, a), nil
		}
		seen[r.jid] = a
		out = append(out, r)
	}
	return out, "", nil
}

// resolveMembers resolves the people a group tool adds (see resolvePeople).
// A person neither saved nor someone this account sent a message to in
// their DM is refused alone: a stranger who only wrote in is not known.
func (s *Server) resolveMembers(ctx context.Context, w wrapper, args []string) (ok []*recipient, refused []refusal, msg string, err error) {
	rs, msg, err := s.resolvePeople(ctx, args, "leave yourself out")
	if err != nil || msg != "" {
		return nil, nil, msg, err
	}
	for _, r := range rs {
		known := false
		if r.chatID != 0 {
			if err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE chat_id = ? AND from_me = 1)`, r.chatID).Scan(&known); err != nil {
				return nil, nil, "", err
			}
		}
		if !known && r.person != nil {
			c, found, err := store.PersonCandidateByID(ctx, s.DB, r.person.ID)
			if err != nil {
				return nil, nil, "", err
			}
			known = found && c.Saved
		}
		if !known {
			refused = append(refused, refusal{w.who(r), notKnown})
			continue
		}
		ok = append(ok, r)
	}
	return ok, refused, "", nil
}

// precheckMembers checks with WhatsApp the numbers no chat proves: a
// number without an account is refused.
func (s *Server) precheckMembers(ctx context.Context, w wrapper, rs []*recipient, refused []refusal) ([]*recipient, []refusal, error) {
	var out []*recipient
	for _, r := range rs {
		msg, err := s.precheck(ctx, r)
		if err != nil {
			return nil, nil, err
		}
		if msg != "" {
			refused = append(refused, refusal{w.who(r), "not added: no WhatsApp account"})
			continue
		}
		out = append(out, r)
	}
	return out, refused, nil
}

// participantFor finds r in WhatsApp's answer: under the JID it was asked
// by, its phone JID or LID, or any JID stored for the person.
func participantFor(r *recipient, ps []types.GroupParticipant) *types.GroupParticipant {
	jids := append([]string{r.jid.ToNonAD().String()}, r.jids...)
	for i := range ps {
		for _, j := range []types.JID{ps[i].JID, ps[i].PhoneNumber, ps[i].LID} {
			if !j.IsEmpty() && slices.Contains(jids, j.ToNonAD().String()) {
				return &ps[i]
			}
		}
	}
	return nil
}

// participantOutcome words WhatsApp's answer for one person: added, or why not.
func participantOutcome(p *types.GroupParticipant) (added bool, text string) {
	switch {
	case p == nil:
		return false, "not added: WhatsApp did not answer for them"
	case p.Error == 0:
		return true, "added"
	case p.Error == 403:
		return false, "not added: their privacy settings let only their contacts add them; offer to send them the invite link (whatsapp_group_invite)"
	case p.Error == 408:
		return false, "not added: they left this group recently; send them the invite link (whatsapp_group_invite)"
	case p.Error == 409:
		return false, "already in the group"
	}
	return false, "not added (WhatsApp error " + strconv.Itoa(p.Error) + ")"
}

// peopleLines renders one line per person: the resolved ones by WhatsApp's
// answer, then the refused ones. It returns how many were added.
func peopleLines(w wrapper, rs []*recipient, ps []types.GroupParticipant, refused []refusal) (string, int) {
	var b strings.Builder
	added := 0
	for _, r := range rs {
		ok, text := participantOutcome(participantFor(r, ps))
		if ok {
			added++
		}
		fmt.Fprintf(&b, "- %s: %s\n", w.who(r), text)
	}
	b.WriteString(refusalLines(refused))
	return b.String(), added
}

// rateLimited reports a WhatsApp answer that the account sends too much.
func rateLimited(err error) bool { return errors.Is(err, whatsmeow.ErrIQRateOverLimit) }

// mayHaveActed reports a failed call WhatsApp may still have carried out.
// Only two failures are definite: one raised before anything was sent
// (wa.ErrNotSendable) and an error WhatsApp answered with (an IQError with
// a code). A timeout, a disconnection or an answer that cannot be parsed
// can come after the request reached WhatsApp.
func mayHaveActed(err error) bool {
	if err == nil || errors.Is(err, wa.ErrNotSendable) {
		return false
	}
	var iq *whatsmeow.IQError
	return !errors.As(err, &iq) || iq.Code == 0
}

// followUpFailed words a description or photo a new group did not get.
func followUpFailed(what string, err error) string {
	if mayHaveActed(err) {
		return fmt.Sprintf("The %s was not confirmed (%v): check with whatsapp_read_chat before setting it with whatsapp_group_update.\n", what, err)
	}
	return fmt.Sprintf("The %s was not set (%v): set it with whatsapp_group_update.\n", what, err)
}

const rateLimitText = "WhatsApp is rate-limiting this account: stop and try again in an hour at the earliest"

// storeGroup stores a group's info as WhatsApp gave it and returns its chat id.
func (s *Server) storeGroup(ctx context.Context, info *types.GroupInfo) (int64, error) {
	var id int64
	err := s.DB.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		id, err = wa.StoreGroupInfo(ctx, tx, info, s.now())
		return err
	})
	return id, err
}

// groupTarget is a group as WhatsApp lists it now, with my place in it.
type groupTarget struct {
	chat  *store.ChatRow
	jid   types.JID
	info  *types.GroupInfo
	me    *types.GroupParticipant
	label string // "group "Calcetto" (c_2)"
}

// groupFor resolves chat to a group and asks WhatsApp for its current info
// and members, which it stores; msg starts with not ("Not changed") and
// says why the group cannot be acted on (not a group, not a member).
func (s *Server) groupFor(ctx context.Context, w wrapper, arg, not string) (*groupTarget, string, error) {
	g, msg, err := s.storedGroup(ctx, w, arg, not)
	if g == nil {
		return nil, msg, err
	}
	g.info, err = s.Groups.GetGroupInfo(ctx, g.jid)
	switch {
	case errors.Is(err, whatsmeow.ErrNotInGroup):
		return nil, fmt.Sprintf("%s: you are not in %s (left or removed)", not, g.label), nil
	case errors.Is(err, whatsmeow.ErrGroupNotFound):
		return nil, fmt.Sprintf("%s: %s no longer exists", not, g.label), nil
	case rateLimited(err):
		return nil, fmt.Sprintf("%s: %s", not, rateLimitText), nil
	case err != nil:
		return nil, fmt.Sprintf("%s: cannot read %s from WhatsApp: %v", not, g.label, err), nil
	}
	if _, err := s.storeGroup(ctx, g.info); err != nil {
		s.logger().Warn("store group info", "group", g.jid, "err", err)
	}
	mine := s.myJIDs()
	for i, p := range g.info.Participants {
		for _, j := range []types.JID{p.JID, p.PhoneNumber, p.LID} {
			if !j.IsEmpty() && slices.Contains(mine, j.ToNonAD().String()) {
				g.me = &g.info.Participants[i]
			}
		}
	}
	if g.me == nil {
		return nil, fmt.Sprintf("%s: you are not in %s (left or removed)", not, g.label), nil
	}
	return g, "", nil
}

// storedGroup resolves chat to a stored group without asking WhatsApp; msg
// starts with not and says why chat is no group.
func (s *Server) storedGroup(ctx context.Context, w wrapper, arg, not string) (*groupTarget, string, error) {
	c, msg := s.resolveChat(ctx, arg)
	if c == nil {
		return nil, not + ": " + msg, nil
	}
	g := &groupTarget{chat: c, label: fmt.Sprintf("group %s (%s)", w.chatName(c), chatID(c.ID))}
	if c.Kind != "group" {
		return nil, fmt.Sprintf("%s: %s is a %s chat, not a group", not, chatID(c.ID), c.Kind), nil
	}
	var err error
	if g.jid, err = types.ParseJID(c.JID); err != nil {
		return nil, "", err
	}
	return g, "", nil
}

// notAdmin is the refusal of a change only admins can make.
func (g *groupTarget) notAdmin(not, what string) string {
	return fmt.Sprintf("%s: you are not an admin of %s; only admins can %s. Ask an admin, or ask to be made one.", not, g.label, what)
}

// ---- whatsapp_group_update ----

type groupUpdateIn struct {
	Chat          string  `json:"chat" jsonschema:"the group: c_N or its exact name"`
	Name          string  `json:"name,omitempty" jsonschema:"new name, at most 100 characters"`
	Description   *string `json:"description,omitempty" jsonschema:"new description; empty removes it"`
	Path          string  `json:"path,omitempty" jsonschema:"new photo: absolute path of a JPEG or PNG in a folder whatsapp_send_file allows; cropped to a square"`
	Announce      *bool   `json:"announce,omitempty" jsonschema:"true: only admins send messages"`
	Locked        *bool   `json:"locked,omitempty" jsonschema:"true: only admins change name, description and photo"`
	JoinApproval  *bool   `json:"join_approval,omitempty" jsonschema:"true: admins approve who joins by link"`
	MemberAddMode string  `json:"member_add_mode,omitempty" jsonschema:"who adds members"`
}

// groupStep is one change of whatsapp_group_update.
type groupStep struct {
	what  string // "name", "announce"
	done  string // what the result says once it is done
	admin bool   // only admins may make it, whatever the lock
	do    func(ctx context.Context) error
}

func onOff(b bool, on, off string) string {
	if b {
		return on
	}
	return off
}

func (s *Server) groupUpdate(ctx context.Context, _ *mcp.CallToolRequest, in groupUpdateIn) (*mcp.CallToolResult, error) {
	const not = "Not changed"
	name := strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(name); n > maxGroupName {
		return errResult("name is %d characters: at most %d", n, maxGroupName)
	}
	if in.Description != nil {
		if n := utf8.RuneCountInString(*in.Description); n > maxGroupDescription {
			return errResult("description is %d characters: at most %d", n, maxGroupDescription)
		}
	}
	var mode types.GroupMemberAddMode
	switch in.MemberAddMode {
	case "":
	case "admins":
		mode = types.GroupMemberAddModeAdmin
	case "all":
		mode = types.GroupMemberAddModeAllMember
	default:
		return errResult("member_add_mode must be admins or all, got %q", in.MemberAddMode)
	}
	path := strings.TrimSpace(in.Path)
	if name == "" && in.Description == nil && path == "" && in.Announce == nil && in.Locked == nil && in.JoinApproval == nil && mode == "" {
		return errResult("nothing to change: give name, description, path, announce, locked, join_approval or member_add_mode")
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if msg := s.groupBlocked(not); msg != "" {
		return errResult("%s", msg)
	}
	w := newWrapper(s.now())
	var photo *outgoing.GroupPhoto
	if path != "" {
		policy, err := s.filePolicy()
		if err != nil {
			return errResult("%s: the send-file settings cannot be read: %v", not, err)
		}
		if photo, err = outgoing.PrepareGroupPhoto(policy, path); err != nil {
			return errResult("%s: %s", not, w.wrap(err.Error()))
		}
	}
	reqCtx := ctx
	// The calls run to the end on their own deadline once they started.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
	defer cancel()
	g, msg, err := s.groupFor(ctx, w, in.Chat, not)
	if err != nil || msg != "" {
		if err != nil {
			return nil, err
		}
		return errResult("%s", msg)
	}
	var steps []groupStep
	if name != "" {
		steps = append(steps, groupStep{"name", "set to " + w.wrap(name), false, func(ctx context.Context) error {
			return s.Groups.SetGroupName(ctx, g.jid, name)
		}})
	}
	if d := in.Description; d != nil {
		steps = append(steps, groupStep{"description", onOff(*d == "", "removed", "set"), false, func(ctx context.Context) error {
			return s.Groups.SetGroupTopic(ctx, g.jid, g.info.TopicID, *d)
		}})
	}
	if photo != nil {
		steps = append(steps, groupStep{"photo", "set from " + w.wrap(photo.FileName), false, func(ctx context.Context) error {
			return s.Groups.SetGroupPhoto(ctx, g.jid, photo.Data)
		}})
	}
	if v := in.Announce; v != nil {
		steps = append(steps, groupStep{"announce", onOff(*v, "on: only admins send messages", "off: everyone sends messages"), true,
			func(ctx context.Context) error { return s.Groups.SetGroupAnnounce(ctx, g.jid, *v) }})
	}
	if v := in.Locked; v != nil {
		steps = append(steps, groupStep{"locked", onOff(*v, "on: only admins change name, description and photo", "off: everyone changes them"), true,
			func(ctx context.Context) error { return s.Groups.SetGroupLocked(ctx, g.jid, *v) }})
	}
	if v := in.JoinApproval; v != nil {
		steps = append(steps, groupStep{"join_approval", onOff(*v, "on: admins approve who joins by link", "off: anyone with the link joins"), true,
			func(ctx context.Context) error { return s.Groups.SetGroupJoinApprovalMode(ctx, g.jid, *v) }})
	}
	if mode != "" {
		steps = append(steps, groupStep{"member_add_mode", onOff(mode == types.GroupMemberAddModeAdmin, "only admins add members", "every member adds members"), true,
			func(ctx context.Context) error { return s.Groups.SetGroupMemberAddMode(ctx, g.jid, mode) }})
	}
	if !g.me.IsAdmin {
		for _, st := range steps {
			if st.admin || g.info.IsLocked {
				what := "change its settings"
				if !st.admin {
					what = "change its " + st.what + " while it is locked"
				}
				return errResult("%s", g.notAdmin(not, what))
			}
		}
	}
	// Paced after every local check (group lookup, admin and lock), so a refused call uses no slot.
	if res := s.paced(reqCtx, not, pacing.Action{}, types.JID{}); res != nil {
		return res, nil
	}

	var b strings.Builder
	done, stopped, unconfirmed := 0, false, false
	for _, st := range steps {
		if stopped {
			fmt.Fprintf(&b, "- %s: not tried\n", st.what)
			continue
		}
		err := st.do(ctx)
		switch {
		case err == nil:
			done++
			fmt.Fprintf(&b, "- %s: %s\n", st.what, st.done)
		case rateLimited(err):
			stopped = true
			fmt.Fprintf(&b, "- %s: not changed: %s\n", st.what, rateLimitText)
		case mayHaveActed(err):
			stopped, unconfirmed = true, true
			fmt.Fprintf(&b, "- %s: not confirmed (%v): it may have changed; check with whatsapp_read_chat before trying again\n", st.what, err)
		default:
			fmt.Fprintf(&b, "- %s: not changed: %v\n", st.what, err)
		}
		if err == nil && st.what == "name" {
			if err := store.SetChatName(ctx, s.DB, g.chat.ID, name); err != nil {
				s.logger().Warn("store group name", "err", err)
			}
		}
		if err == nil && st.what == "description" {
			if _, err := s.DB.ExecContext(ctx, `UPDATE chats SET description = ? WHERE id = ?`, *in.Description, g.chat.ID); err != nil {
				s.logger().Warn("store group description", "err", err)
			}
		}
	}
	body := strings.TrimRight(b.String(), "\n")
	switch {
	case unconfirmed:
		// One change may have been made: never a plain "Not changed".
		res := textResult(fmt.Sprintf("Not confirmed: %s, %d of %d changes made and one more may have been:\n%s", g.label, done, len(steps), body))
		res.IsError = done == 0
		return res, nil
	case done == 0:
		return errResult("%s: %s:\n%s", not, g.label, body)
	}
	return textResult(fmt.Sprintf("Changed %s, %d of %d changes made:\n%s", g.label, done, len(steps), body)), nil
}

// ---- whatsapp_group_members ----

type groupMembersIn struct {
	Chat   string   `json:"chat" jsonschema:"the group: c_N or its exact name"`
	Action string   `json:"action" jsonschema:"what to do"`
	People []string `json:"people,omitempty" jsonschema:"the people (p_N, c_N of their chat, a phone number or an exact name); not for requests and leave"`
}

// memberAction is one action of whatsapp_group_members.
type memberAction struct {
	name   string
	done   string // the result word: "removed"
	change whatsmeow.ParticipantChange
	req    whatsmeow.ParticipantRequestChange
}

var memberActions = []memberAction{
	{name: "add", done: "added", change: whatsmeow.ParticipantChangeAdd},
	{name: "remove", done: "removed", change: whatsmeow.ParticipantChangeRemove},
	{name: "promote", done: "made admin", change: whatsmeow.ParticipantChangePromote},
	{name: "demote", done: "no longer admin", change: whatsmeow.ParticipantChangeDemote},
	{name: "approve", done: "approved", req: whatsmeow.ParticipantChangeApprove},
	{name: "reject", done: "rejected", req: whatsmeow.ParticipantChangeReject},
	{name: "requests"},
	{name: "leave"},
}

func memberActionNames() []any {
	out := make([]any, len(memberActions))
	for i, a := range memberActions {
		out[i] = a.name
	}
	return out
}

// sameAccount reports whether p is r: under any JID WhatsApp lists for p
// and any JID stored for r.
func sameAccount(r *recipient, jids ...types.JID) bool {
	mine := append([]string{r.jid.ToNonAD().String()}, r.jids...)
	for _, j := range jids {
		if !j.IsEmpty() && slices.Contains(mine, j.ToNonAD().String()) {
			return true
		}
	}
	return false
}

// answerFor finds the participant WhatsApp answered for the member p.
func answerFor(p *types.GroupParticipant, ans []types.GroupParticipant) *types.GroupParticipant {
	for i := range ans {
		for _, j := range []types.JID{ans[i].JID, ans[i].PhoneNumber, ans[i].LID} {
			for _, k := range []types.JID{p.JID, p.PhoneNumber, p.LID} {
				if !j.IsEmpty() && !k.IsEmpty() && j.ToNonAD() == k.ToNonAD() {
					return &ans[i]
				}
			}
		}
	}
	return nil
}

// requester renders an account that asked to join: its person if stored.
func (s *Server) requester(ctx context.Context, w wrapper, jid types.JID) string {
	p, err := store.PersonByJID(ctx, s.DB, jid.ToNonAD().String())
	if err != nil {
		s.logger().Warn("person of a join request", "err", err)
	}
	if p != nil {
		return personID(p.ID) + " " + w.label(p)
	}
	if jid.Server == types.DefaultUserServer {
		return people.FormatPhone("+" + jid.User)
	}
	return "an account whose number WhatsApp hides (" + jid.User + ")"
}

// target is one person a member action acts on, under the JID WhatsApp
// lists them by in this group.
type target struct {
	who string
	jid types.JID
	p   *types.GroupParticipant // the member, for remove, promote, demote
}

func (s *Server) groupMembers(ctx context.Context, _ *mcp.CallToolRequest, in groupMembersIn) (*mcp.CallToolResult, error) {
	const not = "Not changed"
	i := slices.IndexFunc(memberActions, func(a memberAction) bool { return a.name == in.Action })
	if i < 0 {
		return errResult("action must be one of add, remove, promote, demote, approve, reject, requests, leave; got %q", in.Action)
	}
	act := memberActions[i]
	list := act.name == "requests" || act.name == "leave"
	if list && len(in.People) > 0 {
		return errResult("action %s takes no people", act.name)
	}
	w := newWrapper(s.now())
	var rs []*recipient
	var refused []refusal
	if !list {
		var msg string
		var err error
		if act.name == "add" {
			rs, refused, msg, err = s.resolveMembers(ctx, w, in.People)
		} else {
			rs, msg, err = s.resolvePeople(ctx, in.People, "use action leave to leave the group")
		}
		if err != nil {
			return nil, err
		}
		if msg != "" {
			return errResult("%s: %s", not, msg)
		}
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if msg := s.groupBlocked(not); msg != "" {
		return errResult("%s", msg)
	}
	reqCtx := ctx
	// The calls run to the end on their own deadline once they started.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
	defer cancel()
	g, msg, err := s.groupFor(ctx, w, in.Chat, not)
	if err != nil {
		return nil, err
	}
	if msg != "" {
		return errResult("%s", msg)
	}
	switch {
	case act.name == "leave":
		if res := s.paced(reqCtx, not, pacing.Action{}, types.JID{}); res != nil {
			return res, nil
		}
		return s.leaveGroup(ctx, g)
	case act.name == "add" && !g.me.IsAdmin && g.info.MemberAddMode != types.GroupMemberAddModeAllMember:
		return errResult("%s", g.notAdmin(not, "add members"))
	case act.name == "requests" && !g.me.IsAdmin:
		return errResult("%s", g.notAdmin(not, "see requests to join"))
	case act.name != "add" && !g.me.IsAdmin:
		return errResult("%s", g.notAdmin(not, act.name+" "+onOff(act.req != "", "requests to join", "members")))
	}

	var targets []target
	switch {
	case act.name == "add":
		if rs, refused, err = s.precheckMembers(ctx, w, rs, refused); err != nil {
			return nil, err
		}
		if len(rs) == 0 {
			return errResult("%s: nobody could be added.\n%s", not, strings.TrimRight(refusalLines(refused), "\n"))
		}
		for _, r := range rs {
			targets = append(targets, target{who: w.who(r), jid: r.jid})
		}
	case act.req != "" || act.name == "requests":
		reqs, err := s.Groups.GetGroupRequestParticipants(ctx, g.jid)
		if msg := groupCallProblem(err, "cannot read the requests to join"); msg != "" {
			return errResult("%s: %s: %s", not, g.label, msg)
		}
		if act.name == "requests" {
			if len(reqs) == 0 {
				return textResult(fmt.Sprintf("No pending requests to join %s.", g.label)), nil
			}
			var b strings.Builder
			fmt.Fprintf(&b, "%d pending %s to join %s:\n", len(reqs), onOff(len(reqs) == 1, "request", "requests"), g.label)
			for _, q := range reqs {
				fmt.Fprintf(&b, "- %s, asked %s\n", s.requester(ctx, w, q.JID), w.ts(q.RequestedAt.Unix()))
			}
			return textResult(strings.TrimRight(b.String(), "\n")), nil
		}
		for _, r := range rs {
			k := slices.IndexFunc(reqs, func(q types.GroupParticipantRequest) bool { return sameAccount(r, q.JID) })
			if k < 0 {
				refused = append(refused, refusal{w.who(r), "no pending request to join"})
				continue
			}
			targets = append(targets, target{who: w.who(r), jid: reqs[k].JID})
		}
	default:
		for _, r := range rs {
			k := slices.IndexFunc(g.info.Participants, func(p types.GroupParticipant) bool { return sameAccount(r, p.JID, p.PhoneNumber, p.LID) })
			switch {
			case k < 0:
				refused = append(refused, refusal{w.who(r), "not a member"})
			case act.name == "promote" && g.info.Participants[k].IsAdmin:
				refused = append(refused, refusal{w.who(r), "already an admin"})
			case act.name == "demote" && !g.info.Participants[k].IsAdmin:
				refused = append(refused, refusal{w.who(r), "not an admin"})
			default:
				p := &g.info.Participants[k]
				targets = append(targets, target{who: w.who(r), jid: p.JID, p: p})
			}
		}
	}
	if len(targets) == 0 {
		return errResult("%s: %s:\n%s", not, g.label, strings.TrimRight(refusalLines(refused), "\n"))
	}
	if res := s.paced(reqCtx, not, pacing.Action{}, types.JID{}); res != nil {
		return res, nil
	}

	jids := make([]types.JID, len(targets))
	for k, t := range targets {
		jids[k] = t.jid
	}
	var ans []types.GroupParticipant
	if act.req != "" {
		ans, err = s.Groups.UpdateGroupRequestParticipants(ctx, g.jid, jids, act.req)
	} else {
		ans, err = s.Groups.UpdateGroupParticipants(ctx, g.jid, jids, act.change)
	}
	if mayHaveActed(err) {
		s.refreshGroup(ctx, g)
		return errResult("WhatsApp did not confirm the change (%v): it may have happened. Check %s with whatsapp_read_chat before trying again.", err, g.label)
	}
	if msg := groupCallProblem(err, ""); msg != "" {
		return errResult("%s: %s: %s", not, g.label, msg)
	}
	var b strings.Builder
	done := 0
	for k, t := range targets {
		var text string
		var ok bool
		if act.name == "add" {
			ok, text = participantOutcome(participantFor(rs[k], ans))
		} else {
			ok, text = memberOutcome(act, answerFor(&types.GroupParticipant{JID: t.jid, PhoneNumber: phoneOf(t), LID: lidOf(t)}, ans))
		}
		if ok {
			done++
		}
		fmt.Fprintf(&b, "- %s: %s\n", t.who, text)
	}
	b.WriteString(refusalLines(refused))
	s.refreshGroup(ctx, g)
	return textResult(fmt.Sprintf("Changed %s: %d of %d %s:\n%s", g.label, done, len(targets)+len(refused), act.done,
		strings.TrimRight(b.String(), "\n"))), nil
}

func phoneOf(t target) types.JID {
	if t.p != nil {
		return t.p.PhoneNumber
	}
	return types.EmptyJID
}

func lidOf(t target) types.JID {
	if t.p != nil {
		return t.p.LID
	}
	return types.EmptyJID
}

// memberOutcome words WhatsApp's answer for one person of a remove,
// promote, demote, approve or reject.
func memberOutcome(act memberAction, p *types.GroupParticipant) (bool, string) {
	switch {
	case p == nil:
		return false, "not " + act.done + ": WhatsApp did not answer for them"
	case p.Error == 0:
		return true, act.done
	}
	return false, fmt.Sprintf("not %s (WhatsApp error %d)", act.done, p.Error)
}

// refusalLines renders the people a group tool left out, one per line.
func refusalLines(refused []refusal) string {
	var b strings.Builder
	for _, x := range refused {
		fmt.Fprintf(&b, "- %s: %s\n", x.who, x.why)
	}
	return b.String()
}

// groupCallProblem words a failed group call; "" when err is nil.
func groupCallProblem(err error, what string) string {
	switch {
	case err == nil:
		return ""
	case rateLimited(err):
		return rateLimitText
	case errors.Is(err, whatsmeow.ErrIQNotAuthorized), errors.Is(err, whatsmeow.ErrIQForbidden):
		return "WhatsApp refused: you are not an admin of it"
	case what != "":
		return fmt.Sprintf("%s: %v", what, err)
	}
	return err.Error()
}

// refreshGroup stores the group as WhatsApp lists it after a change.
func (s *Server) refreshGroup(ctx context.Context, g *groupTarget) {
	info, err := s.Groups.GetGroupInfo(ctx, g.jid)
	if err == nil {
		_, err = s.storeGroup(ctx, info)
	}
	if err != nil {
		s.logger().Warn("refresh group after a change", "group", g.jid, "err", err)
	}
}

// leaveGroup leaves g; the stored member list goes with it.
func (s *Server) leaveGroup(ctx context.Context, g *groupTarget) (*mcp.CallToolResult, error) {
	err := s.Groups.LeaveGroup(ctx, g.jid)
	if mayHaveActed(err) {
		return errResult("WhatsApp did not confirm (%v): you may have left %s. Check with whatsapp_read_chat before trying again.", err, g.label)
	}
	if msg := groupCallProblem(err, ""); msg != "" {
		return errResult("Not left: %s: %s", g.label, msg)
	}
	if err := store.ForgetGroupMembers(ctx, s.DB, g.chat.ID); err != nil {
		s.logger().Warn("forget group members", "err", err)
	}
	return textResult(fmt.Sprintf("Left %s. Its messages stay in the archive.", g.label)), nil
}

// ---- whatsapp_group_invite ----

type groupInviteIn struct {
	Chat   string `json:"chat" jsonschema:"the group: c_N or its exact name"`
	Action string `json:"action" jsonschema:"get the current link, or reset it: the old link stops working"`
}

func (s *Server) groupInvite(ctx context.Context, _ *mcp.CallToolRequest, in groupInviteIn) (*mcp.CallToolResult, error) {
	if in.Action != "get" && in.Action != "reset" {
		return errResult("action must be get or reset, got %q", in.Action)
	}
	reset := in.Action == "reset"
	not := onOff(reset, "Not reset", "No link")
	w := newWrapper(s.now())
	g, msg, err := s.storedGroup(ctx, w, in.Chat, not)
	if g == nil {
		if err != nil {
			return nil, err
		}
		return errResult("%s", msg)
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if msg := s.groupBlocked(not); msg != "" {
		return errResult("%s", msg)
	}
	if res := s.paced(ctx, not, pacing.Action{}, types.JID{}); res != nil {
		return res, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
	defer cancel()
	link, err := s.Groups.GetGroupInviteLink(ctx, g.jid, reset)
	switch {
	case errors.Is(err, whatsmeow.ErrGroupInviteLinkUnauthorized):
		return errResult("%s: you are not an admin of %s; only admins can %s its invite link. Ask an admin for it.", not, g.label, in.Action)
	case errors.Is(err, whatsmeow.ErrNotInGroup):
		return errResult("%s: you are not in %s (left or removed)", not, g.label)
	case errors.Is(err, whatsmeow.ErrGroupNotFound):
		return errResult("%s: %s no longer exists", not, g.label)
	case reset && mayHaveActed(err):
		return errResult("WhatsApp did not confirm (%v): the link of %s may have been reset. Call again with action get to see the current one.", err, g.label)
	case err != nil:
		return errResult("%s: %s: %s", not, g.label, groupCallProblem(err, ""))
	}
	if reset {
		return textResult(fmt.Sprintf("New invite link of %s: %s\nThe old link no longer works.", g.label, link)), nil
	}
	return textResult(fmt.Sprintf("Invite link of %s: %s\nAnyone with it can join: share it only with people the user names.", g.label, link)), nil
}

// ---- whatsapp_group_create ----

type groupCreateIn struct {
	Name           string   `json:"name" jsonschema:"the group's name, at most 100 characters"`
	Participants   []string `json:"participants" jsonschema:"1-20 people: p_N, c_N of their chat, a phone number or an exact name"`
	Description    string   `json:"description,omitempty" jsonschema:"the group's description"`
	Path           string   `json:"path,omitempty" jsonschema:"group photo: absolute path of a JPEG or PNG in a folder whatsapp_send_file allows; cropped to a square"`
	IdempotencyKey string   `json:"idempotency_key,omitempty" jsonschema:"any unique string; a call with the same key within 24 h returns the first result instead of creating again"`
}

var createWords = idemWords{again: "Not created again", done: "already created this", other: "a different group: use a new key",
	unconfirmed: "WhatsApp did not confirm that creation. Check with whatsapp_list_chats whether the group exists; to create anyway, use a new key."}

// groupQuota explains why no group may be created now, "" when one may: at
// most one every groupCreateEvery and groupCreatesPerDay a day.
func (s *Server) groupQuota(ctx context.Context) (string, error) {
	now := s.now()
	last, err := store.GetStateTS(ctx, s.DB, store.KeyGroupCreated)
	if err != nil {
		return "", err
	}
	if !last.IsZero() && now.Sub(last) < groupCreateEvery {
		return fmt.Sprintf("Not created: a group was created at %s; create the next after %s (at most one every %d minutes).",
			fmtTS(last.Unix(), now), fmtTS(last.Add(groupCreateEvery).Unix(), now), int(groupCreateEvery.Minutes())), nil
	}
	n, err := s.countToday(ctx, store.KeyGroupCreatesDay)
	if err != nil {
		return "", err
	}
	if n >= groupCreatesPerDay {
		return fmt.Sprintf("Not created: %d groups created today already, the daily limit; create it tomorrow.", n), nil
	}
	return "", nil
}

// recordGroupCreate counts a group creation WhatsApp may have made.
func (s *Server) recordGroupCreate(ctx context.Context) error {
	if err := store.SetState(ctx, s.DB, store.KeyGroupCreated, strconv.FormatInt(s.now().Unix(), 10)); err != nil {
		return err
	}
	return s.countOneToday(ctx, store.KeyGroupCreatesDay)
}

func (s *Server) groupCreate(ctx context.Context, _ *mcp.CallToolRequest, in groupCreateIn) (*mcp.CallToolResult, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return errResult("name is required: the group's name")
	}
	if n := utf8.RuneCountInString(name); n > maxGroupName {
		return errResult("name is %d characters: at most %d", n, maxGroupName)
	}
	if n := utf8.RuneCountInString(in.Description); n > maxGroupDescription {
		return errResult("description is %d characters: at most %d", n, maxGroupDescription)
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	args := make([]string, len(in.Participants))
	for i, p := range in.Participants {
		args[i] = strings.TrimSpace(p)
	}
	fp := fingerprint(toolGroupCreate, name, strings.Join(args, "\x00"), in.Description, strings.TrimSpace(in.Path))
	if res, msg, err := s.idemLookupAs(ctx, in.IdempotencyKey, fp, createWords); err != nil || msg != "" || res != nil {
		if msg != "" {
			return errResult("%s", msg)
		}
		return res, err
	}
	w := newWrapper(s.now())
	rs, refused, msg, err := s.resolveMembers(ctx, w, args)
	if err != nil {
		return nil, err
	}
	if msg != "" {
		return errResult("Not created: %s", msg)
	}
	nobody := func(refused []refusal) (*mcp.CallToolResult, error) {
		lines, _ := peopleLines(w, nil, nil, refused)
		return errResult("Not created: nobody could be added.\n%s", lines)
	}
	if len(rs) == 0 {
		return nobody(refused)
	}
	if msg := s.groupBlocked("Not created"); msg != "" {
		return errResult("%s", msg)
	}
	var photo *outgoing.GroupPhoto
	if strings.TrimSpace(in.Path) != "" {
		policy, err := s.filePolicy()
		if err != nil {
			return errResult("Not created: the send-file settings cannot be read: %v", err)
		}
		// Paths can come from a sender (files in the media folder).
		if photo, err = outgoing.PrepareGroupPhoto(policy, in.Path); err != nil {
			return errResult("Not created: %s", w.wrap(err.Error()))
		}
	}
	if msg, err := s.groupQuota(ctx); err != nil || msg != "" {
		if err != nil {
			return nil, err
		}
		return errResult("%s", msg)
	}
	if rs, refused, err = s.precheckMembers(ctx, w, rs, refused); err != nil {
		return errResult("Not created: %v", err)
	}
	if len(rs) == 0 {
		return nobody(refused)
	}

	if res := s.paced(ctx, "Not created", pacing.Action{}, types.JID{}); res != nil {
		return res, nil
	}
	// Once the request is on the wire, a cancelled MCP request must not
	// abandon it: the creation and its follow-ups run on their own deadline.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
	defer cancel()
	label := "group " + w.wrap(name)
	unconfirmed, _ := errResult("WhatsApp did not confirm the creation. The group may exist: check with whatsapp_list_chats before creating it again.")
	if err := s.idemSave(ctx, in.IdempotencyKey, fp, unconfirmed, &sendResult{Recipient: label, Unconfirmed: true}); err != nil {
		return errResult("Not created: cannot record the idempotency key: %v", err)
	}
	jids := make([]types.JID, len(rs))
	for i, r := range rs {
		jids[i] = r.jid
	}
	info, err := s.Groups.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: name, Participants: jids})
	if mayHaveActed(err) {
		s.logger().Warn("group creation not confirmed", "err", err)
		if err := s.recordGroupCreate(ctx); err != nil {
			s.logger().Error("record group creation", "err", err)
		}
		return unconfirmed, nil // the unconfirmed record stays under the key
	}
	if err != nil {
		if in.IdempotencyKey != "" {
			if derr := store.DeleteState(ctx, s.DB, store.KeySendIdempotency+in.IdempotencyKey); derr != nil {
				s.logger().Error("drop idempotency key", "err", derr)
			}
		}
		switch {
		case rateLimited(err):
			return errResult("Not created: %s.", rateLimitText)
		case errors.Is(err, whatsmeow.ErrIQNotAcceptable):
			return errResult("Not created: WhatsApp refused the request (%v); a shorter name may pass.", err)
		}
		return errResult("Not created: %v", err)
	}
	if err := s.recordGroupCreate(ctx); err != nil {
		s.logger().Error("record group creation", "err", err)
	}

	var b strings.Builder
	chat := ""
	if id, err := s.storeGroup(ctx, info); err != nil {
		s.logger().Error("store created group", "group", info.JID, "err", err)
	} else {
		chat = " as " + chatID(id)
	}
	lines, added := peopleLines(w, rs, info.Participants, refused)
	fmt.Fprintf(&b, "Created %s%s. %d of %d added:\n%s", label, chat, added, len(rs)+len(refused), lines)
	// The group exists whatever happens now: a failed step is reported, and
	// the result stays a success.
	if in.Description != "" {
		if err := s.Groups.SetGroupTopic(ctx, info.JID, info.TopicID, in.Description); err != nil {
			b.WriteString(followUpFailed("description", err))
		} else {
			if _, err := s.DB.ExecContext(ctx, `UPDATE chats SET description = ? WHERE jid = ?`, in.Description, info.JID.String()); err != nil {
				s.logger().Warn("store group description", "err", err)
			}
			b.WriteString("Description set.\n")
		}
	}
	if photo != nil {
		if err := s.Groups.SetGroupPhoto(ctx, info.JID, photo.Data); err != nil {
			b.WriteString(followUpFailed("photo", err))
		} else {
			fmt.Fprintf(&b, "Photo set from %s.\n", w.wrap(photo.FileName))
		}
	}
	res := textResult(strings.TrimRight(b.String(), "\n"))
	if err := s.idemSave(ctx, in.IdempotencyKey, fp, res, &sendResult{Recipient: label, ChatID: strings.TrimPrefix(chat, " as ")}); err != nil {
		s.logger().Error("save idempotency key", "err", err)
	}
	return res, nil
}

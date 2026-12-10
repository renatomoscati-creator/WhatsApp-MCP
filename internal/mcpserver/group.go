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
}

const toolGroupCreate = "whatsapp_group_create"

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
			"people they have chatted with. Returns the new c_N and who was added; offer whatsapp_group_invite's link to anyone "+
			"refused. At most 1 group every 10 minutes and %d a day.", maxGroupPeople, groupCreatesPerDay),
		InputSchema: schemaFor[groupCreateIn](nil),
		Annotations: groupAnnotations("Create a WhatsApp group", false),
	}, s.groupCreate)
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
const notKnown = "not added: neither saved in the address book nor someone you have chatted with; send them the invite link (whatsapp_group_invite) if the user wants them in"

// who renders a resolved person for a group result.
func (w wrapper) who(r *recipient) string {
	if r.person == nil {
		return people.FormatPhone("+" + r.jid.User)
	}
	return personID(r.person.ID) + " " + w.label(r.person)
}

// resolveMembers resolves the people a group tool adds, all of them before
// any call to WhatsApp: an id, number or name it cannot resolve to exactly
// one person, a group, me or a person named twice refuses the call (msg).
// A person neither saved nor someone the user wrote with is refused alone.
func (s *Server) resolveMembers(ctx context.Context, w wrapper, args []string) (ok []*recipient, refused []refusal, msg string, err error) {
	if len(args) == 0 {
		return nil, nil, "name at least one person: " + peopleHelp, nil
	}
	if len(args) > maxGroupPeople {
		return nil, nil, fmt.Sprintf("%d people named: at most %d per call", len(args), maxGroupPeople), nil
	}
	seen := map[types.JID]string{}
	for _, a := range args {
		r, msg, err := s.resolveRecipient(ctx, a)
		if err != nil {
			return nil, nil, "", err
		}
		if msg != "" {
			msg = strings.TrimPrefix(strings.TrimPrefix(msg, "Not sent: "), "to is required: ")
			return nil, nil, fmt.Sprintf("%q: %s", a, strings.ReplaceAll(msg, "with to set to ", "with ")), nil
		}
		switch {
		case r.kind == "group":
			return nil, nil, fmt.Sprintf("%q is a group: name people", a), nil
		case r.person != nil && r.person.IsMe:
			return nil, nil, fmt.Sprintf("%q is you: leave yourself out", a), nil
		}
		if prev, dup := seen[r.jid]; dup {
			return nil, nil, fmt.Sprintf("%q and %q are the same person: name each once", prev, a), nil
		}
		seen[r.jid] = a
		known := r.exchanged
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
	for _, x := range refused {
		fmt.Fprintf(&b, "- %s: %s\n", x.who, x.why)
	}
	return b.String(), added
}

// rateLimited reports a WhatsApp answer that the account sends too much.
func rateLimited(err error) bool { return errors.Is(err, whatsmeow.ErrIQRateOverLimit) }

// timedOut reports a call WhatsApp did not answer in time: it may have acted.
func timedOut(err error) bool {
	return errors.Is(err, whatsmeow.ErrIQTimedOut) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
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

	// Once the request is on the wire, a cancelled MCP request must not
	// abandon it: the creation and its follow-ups run on their own deadline.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
	defer cancel()
	label := "group " + w.wrap(name)
	unconfirmed, _ := errResult("WhatsApp did not confirm the creation in time. The group may exist: check with whatsapp_list_chats before creating it again.")
	if err := s.idemSave(ctx, in.IdempotencyKey, fp, unconfirmed, &sendResult{Recipient: label, Unconfirmed: true}); err != nil {
		return errResult("Not created: cannot record the idempotency key: %v", err)
	}
	jids := make([]types.JID, len(rs))
	for i, r := range rs {
		jids[i] = r.jid
	}
	info, err := s.Groups.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: name, Participants: jids})
	if err != nil && timedOut(err) {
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
			fmt.Fprintf(&b, "The description was not set (%v): set it with whatsapp_group_update.\n", err)
		} else {
			if _, err := s.DB.ExecContext(ctx, `UPDATE chats SET description = ? WHERE jid = ?`, in.Description, info.JID.String()); err != nil {
				s.logger().Warn("store group description", "err", err)
			}
			b.WriteString("Description set.\n")
		}
	}
	if photo != nil {
		if err := s.Groups.SetGroupPhoto(ctx, info.JID, photo.Data); err != nil {
			fmt.Fprintf(&b, "The photo was not set (%v): set it with whatsapp_group_update.\n", err)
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

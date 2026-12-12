package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
)

// GroupMember is one member of a group as WhatsApp lists it.
type GroupMember struct {
	JID      string // as the group lists it: phone JID or LID
	PhoneJID string // the phone JID listed with a LID, "" when unknown
	Admin    bool
	Person   *PersonRef // the stored person with this JID or phone JID; nil when none
}

// GroupDetails is what read_chat shows about a group besides its messages.
type GroupDetails struct {
	Description string
	// MembersAt is when the member list was fetched; 0 while none is known,
	// and then Members is empty.
	MembersAt int64
	Members   []GroupMember // admins first, then by name
}

// membersSlack is how much older than the member list a live change may be
// and still apply: WhatsApp's clock and this computer's differ a little. An
// older change is part of the list already.
const membersSlack = 60

// ReplaceGroupMembers stores the whole member list of a group, fetched at
// at (unix seconds).
func ReplaceGroupMembers(ctx context.Context, e Execer, chatID int64, members []GroupMember, at int64) error {
	if _, err := e.ExecContext(ctx, `DELETE FROM group_members WHERE chat_id = ?`, chatID); err != nil {
		return err
	}
	for _, m := range members {
		if _, err := e.ExecContext(ctx, `INSERT INTO group_members(chat_id, jid, phone_jid, admin) VALUES (?, ?, ?, ?)
			ON CONFLICT(chat_id, jid) DO UPDATE SET phone_jid = excluded.phone_jid, admin = excluded.admin`,
			chatID, m.JID, m.PhoneJID, m.Admin); err != nil {
			return err
		}
	}
	_, err := e.ExecContext(ctx, `UPDATE chats SET members_at = ? WHERE id = ?`, at, chatID)
	return err
}

// ForgetGroupMembers drops the member list of a group this account is no
// longer in: nothing keeps it current.
func ForgetGroupMembers(ctx context.Context, e Execer, chatID int64) error {
	if _, err := e.ExecContext(ctx, `DELETE FROM group_members WHERE chat_id = ?`, chatID); err != nil {
		return err
	}
	_, err := e.ExecContext(ctx, `UPDATE chats SET members_at = NULL WHERE id = ?`, chatID)
	return err
}

// GroupsWithMembers returns the ids of the group chats that hold a member list.
func GroupsWithMembers(ctx context.Context, e Execer) ([]int64, error) {
	rows, err := e.QueryContext(ctx, `SELECT id FROM chats WHERE members_at IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// GroupDelta is a live change to a group's members, with JIDs as WhatsApp
// reports them: a member's phone JID or LID, whichever the list holds.
type GroupDelta struct {
	At                           int64 // unix seconds
	Join, Leave, Promote, Demote []string
}

// ApplyGroupDelta applies d to the member list of a group when one is known
// and d is not older than it. self holds my own JIDs: when I leave, the list
// is dropped, since nothing keeps it current.
func ApplyGroupDelta(ctx context.Context, e Execer, chatID int64, d GroupDelta, self []string) error {
	var at sql.NullInt64
	err := e.QueryRowContext(ctx, `SELECT members_at FROM chats WHERE id = ?`, chatID).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!at.Valid || d.At < at.Int64-membersSlack) {
		return nil
	}
	if err != nil {
		return err
	}
	if slices.ContainsFunc(d.Leave, func(j string) bool { return slices.Contains(self, j) }) {
		return ForgetGroupMembers(ctx, e, chatID)
	}
	for _, j := range d.Join {
		if _, err := e.ExecContext(ctx, `INSERT INTO group_members(chat_id, jid) SELECT ?1, ?2
			WHERE NOT EXISTS (SELECT 1 FROM group_members WHERE chat_id = ?1 AND `+sameMember+`)`, chatID, j); err != nil {
			return err
		}
	}
	for _, j := range d.Leave {
		if _, err := e.ExecContext(ctx, `DELETE FROM group_members WHERE chat_id = ?1 AND `+sameMember, chatID, j); err != nil {
			return err
		}
	}
	for _, x := range []struct {
		jids  []string
		admin bool
	}{{d.Promote, true}, {d.Demote, false}} {
		for _, j := range x.jids {
			res, err := e.ExecContext(ctx, `UPDATE group_members SET admin = ?3 WHERE chat_id = ?1 AND `+sameMember, chatID, j, x.admin)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 {
				continue
			}
			if _, err := e.ExecContext(ctx, `INSERT INTO group_members(chat_id, jid, admin) VALUES (?, ?, ?)`, chatID, j, x.admin); err != nil {
				return err
			}
		}
	}
	return nil
}

// sameMember matches a stored member row (group_members) to the JID ?2 a
// change names: the JID the row is listed under, the phone JID listed with
// its LID, or another JID of the same person, as when the list holds a
// member's LID and the change their phone JID, or the reverse.
const sameMember = `(jid = ?2 OR phone_jid = ?2 OR (SELECT person_id FROM jids WHERE jid = ?2) IN
	(SELECT person_id FROM jids WHERE jid IN (group_members.jid, group_members.phone_jid)))`

// GroupDetailsOf reads a group's description and member list.
func GroupDetailsOf(ctx context.Context, e Execer, chatID int64) (GroupDetails, error) {
	var g GroupDetails
	var at sql.NullInt64
	err := e.QueryRowContext(ctx, `SELECT description, members_at FROM chats WHERE id = ?`, chatID).Scan(&g.Description, &at)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !at.Valid {
		return g, nil
	}
	if err != nil {
		return g, err
	}
	g.MembersAt = at.Int64
	rows, err := e.QueryContext(ctx, `SELECT m.jid, m.phone_jid, m.admin, p.id, p.display_name, p.name_source, p.phone_e164, p.is_me
		FROM group_members m
		LEFT JOIN persons p ON p.id = COALESCE((SELECT person_id FROM jids WHERE jid = m.jid),
			(SELECT person_id FROM jids WHERE jid = NULLIF(m.phone_jid, '')))
		WHERE m.chat_id = ?
		ORDER BY m.admin DESC, p.id IS NULL, p.display_name COLLATE NOCASE, m.jid`, chatID)
	if err != nil {
		return g, err
	}
	defer rows.Close()
	for rows.Next() {
		var m GroupMember
		var id sql.NullInt64
		var name, source, phone sql.NullString
		var isMe sql.NullBool
		if err := rows.Scan(&m.JID, &m.PhoneJID, &m.Admin, &id, &name, &source, &phone, &isMe); err != nil {
			return g, err
		}
		m.Person = scanPerson(id, name, source, phone, isMe)
		g.Members = append(g.Members, m)
	}
	return g, rows.Err()
}

// PersonByJID returns the person a JID belongs to, or nil.
func PersonByJID(ctx context.Context, e Execer, jid string) (*PersonRef, error) {
	var id sql.NullInt64
	var name, source, phone sql.NullString
	var isMe sql.NullBool
	err := e.QueryRowContext(ctx, `SELECT p.id, p.display_name, p.name_source, p.phone_e164, p.is_me
		FROM jids j JOIN persons p ON p.id = j.person_id WHERE j.jid = ?`, jid).Scan(&id, &name, &source, &phone, &isMe)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return scanPerson(id, name, source, phone, isMe), nil
}

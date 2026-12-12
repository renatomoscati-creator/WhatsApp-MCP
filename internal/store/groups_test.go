package store

import (
	"context"
	"strings"
	"testing"
)

// A live change names a member by phone JID or LID, whichever WhatsApp
// sends, and the list may hold the other: leave, promote, demote and join
// find the member by any JID of theirs.
func TestApplyGroupDeltaMatchesEitherJID(t *testing.T) {
	db, _ := open(t)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO persons(id, display_name, name_source, phone_e164, updated_at) VALUES
			(1, 'Giulia', 'full_name', '+393332222222', 0), (2, 'Luca', 'full_name', '+393333333333', 0), (3, 'Anna', 'full_name', '+393334444444', 0)`,
		`INSERT INTO jids(jid, person_id, kind) VALUES
			('222222222222222@lid', 1, 'lid'), ('393332222222@s.whatsapp.net', 1, 'pn'),
			('333333333333333@lid', 2, 'lid'), ('393333333333@s.whatsapp.net', 2, 'pn'),
			('444444444444444@lid', 3, 'lid'), ('393334444444@s.whatsapp.net', 3, 'pn')`,
		`INSERT INTO chats(id, jid, kind, name, created_at, members_at) VALUES (1, '120363000000000001@g.us', 'group', 'Calcetto', 0, 100)`,
		// Giulia listed by LID without her phone, Luca by phone, Anna by LID with her phone.
		`INSERT INTO group_members(chat_id, jid, phone_jid, admin) VALUES
			(1, '222222222222222@lid', '', 0), (1, '393333333333@s.whatsapp.net', '', 1), (1, '444444444444444@lid', '393334444444@s.whatsapp.net', 0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	list := func() string {
		t.Helper()
		rows, err := db.Query(`SELECT jid || '/' || admin FROM group_members WHERE chat_id = 1 ORDER BY jid`)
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
	apply := func(d GroupDelta) {
		t.Helper()
		d.At = 200
		if err := ApplyGroupDelta(ctx, db, 1, d, []string{"393330000000@s.whatsapp.net"}); err != nil {
			t.Fatal(err)
		}
	}
	// Giulia promoted by phone, Luca demoted by LID, Anna's join by phone repeated.
	apply(GroupDelta{Promote: []string{"393332222222@s.whatsapp.net"}, Demote: []string{"333333333333333@lid"},
		Join: []string{"393334444444@s.whatsapp.net"}})
	want := "222222222222222@lid/1 393333333333@s.whatsapp.net/0 444444444444444@lid/0"
	if got := list(); got != want {
		t.Fatalf("after promote, demote and a repeated join:\n got %s\nwant %s", got, want)
	}
	// Each leaves under the JID the list does not hold.
	apply(GroupDelta{Leave: []string{"393332222222@s.whatsapp.net", "333333333333333@lid", "393334444444@s.whatsapp.net"}})
	if got := list(); got != "" {
		t.Fatalf("after they left: %s", got)
	}
	// A stranger with no stored JIDs is added and promoted by the JID given.
	apply(GroupDelta{Join: []string{"555555555555555@lid"}, Promote: []string{"666666666666666@lid"}})
	if got := list(); got != "555555555555555@lid/0 666666666666666@lid/1" {
		t.Fatalf("strangers: %s", got)
	}
}

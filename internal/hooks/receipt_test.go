package hooks

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// The hook reads the arguments from Claude Code and the daemon from the MCP
// request: any spelling of the same JSON gives the same key.
func TestReceiptKeyCanonical(t *testing.T) {
	key := func(tool, args string) string {
		t.Helper()
		k, err := ReceiptKey("toolu_1", tool, []byte(args))
		if err != nil {
			t.Fatalf("%s: %v", args, err)
		}
		return k
	}
	same := [][]string{
		{`{"name":"Cena","n":1,"people":["p_1","p_2"],"opt":{"y":true,"x":null}}`,
			"{ \"people\" : [\"p_1\", \"p_2\"],\n \"opt\": {\"x\": null, \"y\": true}, \"n\": 1.0, \"name\": \"Cena\" }",
			`{"n":1e0,"name":"Cena","opt":{"x":null,"y":true},"people":["p_1","p_2"]}`},
		{`{"name":"Cena del venerdì 🍕 <&>"}`, `{"name":"Cena del venerdì 🍕 <&>"}`},
		{`{"n":12345678901234567890}`, `{"n":1.2345678901234567890e19}`},
		{``, `null`, `{}`, ` { } `},
	}
	for _, group := range same {
		for _, args := range group[1:] {
			if key("whatsapp_group_create", args) != key("whatsapp_group_create", group[0]) {
				t.Errorf("%s and %s differ", args, group[0])
			}
		}
	}
	base := `{"name":"Cena","n":1}`
	for _, other := range []string{`{"name":"Cena","n":2}`, `{"name":"cena","n":1}`, `{"name":"Cena","n":"1"}`, `{"name":"Cena"}`, `{"name":"Cena","n":1,"x":null}`} {
		if key("whatsapp_group_create", other) == key("whatsapp_group_create", base) {
			t.Errorf("%s has the key of %s", other, base)
		}
	}
	if key("whatsapp_group_update", base) == key("whatsapp_group_create", base) {
		t.Error("two tools share a key")
	}
	if _, err := ReceiptKey("toolu_1", "whatsapp_group_create", []byte(`{"name":`)); err == nil {
		t.Error("broken JSON accepted")
	}
	if _, err := ReceiptKey("", "whatsapp_group_create", []byte(base)); err == nil {
		t.Error("a call without a tool_use_id has a key")
	}
	other, _ := ReceiptKey("toolu_2", "whatsapp_group_create", []byte(base))
	if other == key("whatsapp_group_create", base) {
		t.Error("two calls share a key")
	}
}

// A receipt is consumed once, only by the same call (tool_use_id, tool and
// arguments), only within its TTL; expired ones are deleted.
func TestReceiptConsume(t *testing.T) {
	data := t.TempDir()
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	args := []byte(`{"name":"Cena","participants":["p_1"]}`)
	consume := func(args []byte, at time.Time) bool {
		t.Helper()
		ok, err := ConsumeReceipt(data, "toolu_1", "whatsapp_group_create", args, at)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if consume(args, now) {
		t.Fatal("consumed with no receipt folder")
	}
	if err := WriteReceipt(data, "toolu_1", "whatsapp_group_create", args, now); err != nil {
		t.Fatal(err)
	}
	if consume([]byte(`{"name":"Cena","participants":["p_2"]}`), now) {
		t.Fatal("consumed for other arguments")
	}
	// A call the user denied is never sent: another call with the same
	// arguments has another tool_use_id, and a call without one has none.
	for _, id := range []string{"toolu_2", ""} {
		if ok, _ := ConsumeReceipt(data, id, "whatsapp_group_create", args, now); ok {
			t.Fatalf("consumed by the call %q", id)
		}
	}
	if !consume(args, now.Add(ReceiptTTL-time.Second)) {
		t.Fatal("valid receipt not consumed")
	}
	if consume(args, now) {
		t.Fatal("receipt consumed twice")
	}
	// The hook running twice on one call leaves two receipts.
	for range 2 {
		if err := WriteReceipt(data, "toolu_1", "whatsapp_group_create", args, now); err != nil {
			t.Fatal(err)
		}
	}
	if !consume(args, now) || !consume(args, now) || consume(args, now) {
		t.Fatal("two receipts did not run exactly two calls")
	}
	// Expired and future receipts are refused and deleted.
	if err := WriteReceipt(data, "toolu_1", "whatsapp_group_create", args, now); err != nil {
		t.Fatal(err)
	}
	if err := WriteReceipt(data, "toolu_1", "whatsapp_group_update", args, now.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if consume(args, now.Add(ReceiptTTL+time.Second)) {
		t.Fatal("expired receipt consumed")
	}
	if left, _ := os.ReadDir(ReceiptDir(data)); len(left) != 1 {
		t.Fatalf("after cleanup: %v", left)
	}
	if consume(args, now.Add(-2*time.Minute)) {
		t.Fatal("receipt from the future consumed")
	}
}

// Parallel calls with the same arguments each consume their own receipt,
// never one twice, never another call's.
func TestReceiptParallel(t *testing.T) {
	data := t.TempDir()
	now := time.Now()
	args := []byte(`{"chat":"c_2","action":"add","people":["p_1"]}`)
	const n = 8
	for i := range n {
		if err := WriteReceipt(data, fmt.Sprint("toolu_", i), "whatsapp_group_members", args, now); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := 0
	for i := range 2 * n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := ConsumeReceipt(data, fmt.Sprint("toolu_", i%n), "whatsapp_group_members", args, now)
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				got++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if got != n {
		t.Fatalf("%d calls ran on %d receipts", got, n)
	}
}

// The gate leaves a receipt when it asks, none when it denies, and none
// for tools every gate reaches or that only read.
func TestGateLeavesReceipts(t *testing.T) {
	a := newAuto(t)
	prod := filepath.Join(a.root, "prod")
	count := func() int {
		entries, _ := os.ReadDir(ReceiptDir(prod))
		return len(entries)
	}
	args := map[string]any{"name": "Cena", "participants": []string{"p_1"}}
	if kind, _ := a.call(a.env(false), "s1", "mcp__whatsapp__whatsapp_group_create", args); kind != ask || count() != 1 {
		t.Fatalf("attended: %s, %d receipts", kind, count())
	}
	in := []byte(`{"name":"Cena","participants":["p_1"]}`)
	if ok, _ := ConsumeReceipt(prod, "toolu_01", "whatsapp_group_create", in, a.now.Add(time.Minute)); !ok {
		t.Fatal("the daemon's side does not find the hook's receipt")
	}
	// A call without a tool_use_id asks but leaves none: nothing could match it.
	if kind, _ := a.callRaw(a.env(false), []byte(`{"session_id":"s1","tool_name":"mcp__whatsapp__whatsapp_group_create","tool_input":{"name":"Cena"}}`)); kind != ask || count() != 0 {
		t.Fatalf("no tool_use_id: %s, %d receipts", kind, count())
	}
	if kind, _ := a.call(a.env(true), "sched-1", "mcp__whatsapp__whatsapp_group_create", args); kind != deny || count() != 0 {
		t.Fatalf("unattended: %s, %d receipts", kind, count())
	}
	a.call(a.env(false), "s1", send, map[string]any{"to": "p_1", "text": "x"})
	a.call(a.env(false), "s1", "mcp__whatsapp__whatsapp_read_chat", map[string]any{"chat": "c_1"})
	if count() != 0 {
		t.Fatalf("receipts for a send or a read: %d", count())
	}
	// A server of a profile that is not installed gets none, and no folder.
	a.call(a.env(false), "s1", "mcp__whatsapp-dev__whatsapp_group_create", args)
	if _, err := os.Stat(filepath.Join(a.root, "dev")); !os.IsNotExist(err) {
		t.Fatalf("dev folder: %v", err)
	}
}

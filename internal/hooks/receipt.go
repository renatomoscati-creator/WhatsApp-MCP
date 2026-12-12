package hooks

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A gate receipt proves to the daemon that the PreToolUse gate checked a
// call. The daemon cannot tell which Claude config folder a call comes
// from, and settings an install has not rewritten run the gate only on the
// tools the first release's matcher reaches: for any other acting tool the
// gate leaves a receipt in the profile's data folder when it does not deny,
// and the daemon runs the call only by consuming one. A receipt names the
// call's tool_use_id, which Claude Code gives the hook and sends the server
// in _meta (ToolUseIDMeta): a call the user then denies is never sent, and
// no other call carries its id, so its receipt runs nothing.

// ToolUseIDMeta is the _meta key under which Claude Code sends a tool
// call's tool_use_id to the MCP server.
const ToolUseIDMeta = "claudecode/toolUseId"

// ReceiptTTL is how long a receipt stays valid: long enough for a person
// to answer Claude Code's permission prompt.
const ReceiptTTL = 15 * time.Minute

// firstMatcher is FirstPreToolMatcher as Claude Code applies it, to a whole
// tool name.
var firstMatcher = regexp.MustCompile(`^(?:` + FirstPreToolMatcher + `)$`)

// NeedsReceipt reports whether a call of tool runs only with a receipt: it
// acts (it is not one of ReadTools) and the first release's matcher, which
// old settings still carry, does not reach it. The send tools and the
// history request do not need one: every registered gate checks them.
func NeedsReceipt(tool string) bool {
	return !slices.Contains(ReadTools, tool) && !firstMatcher.MatchString("mcp__whatsapp__"+tool)
}

// ReceiptDir is <data dir>/gate-receipts.
func ReceiptDir(dataDir string) string { return filepath.Join(dataDir, "gate-receipts") }

// ReceiptKey identifies a call: a hash of its tool_use_id, the tool's name
// and its arguments in canonical JSON, so the hook, which reads them from
// Claude Code, and the daemon, which reads them from the MCP request,
// agree whatever the spacing, key order, number spelling or string
// escapes. Missing or null arguments are an empty object. A call without a
// tool_use_id has no key.
func ReceiptKey(toolUseID, tool string, args []byte) (string, error) {
	if toolUseID == "" {
		return "", errors.New("the call has no tool_use_id")
	}
	var v any
	if s := strings.TrimSpace(string(args)); s != "" && s != "null" {
		if err := json.Unmarshal(args, &v); err != nil {
			return "", err
		}
	}
	if v == nil {
		v = map[string]any{}
	}
	canon, err := json.Marshal(v) // maps marshal with sorted keys
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append(append(append(append([]byte(toolUseID), 0), tool...), 0), canon...))
	return hex.EncodeToString(sum[:]), nil
}

// consumeMu serializes ConsumeReceipt.
var consumeMu sync.Mutex

// receiptName is <key>.<unix nanoseconds>.<random>: unique per write, so
// two identical calls leave two receipts.
var receiptName = regexp.MustCompile(`^([0-9a-f]{64})\.(\d{1,20})\.[0-9a-f]{16}$`)

// WriteReceipt leaves a receipt for the call toolUseID of tool with args,
// made at now, in the data folder dataDir. The file is created whole or
// not at all.
func WriteReceipt(dataDir, toolUseID, tool string, args []byte, now time.Time) error {
	key, err := ReceiptKey(toolUseID, tool, args)
	if err != nil {
		return err
	}
	dir := ReceiptDir(dataDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	name := key + "." + strconv.FormatInt(now.UnixNano(), 10) + "." + hex.EncodeToString(nonce[:])
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// ConsumeReceipt takes one valid receipt for the call toolUseID of tool
// with args from the data folder dataDir and reports whether there was one. A receipt is
// valid from a minute before now (clock skew) to ReceiptTTL after it was
// written; expired ones are deleted on the way. Only the profile's daemon,
// one process, consumes receipts: consumeMu makes each list-and-delete
// whole, so two calls never take the same receipt. The file system cannot:
// on Windows two concurrent deletes or renames of one file both succeed.
func ConsumeReceipt(dataDir, toolUseID, tool string, args []byte, now time.Time) (bool, error) {
	if toolUseID == "" {
		return false, nil
	}
	consumeMu.Lock()
	defer consumeMu.Unlock()
	key, err := ReceiptKey(toolUseID, tool, args)
	if err != nil {
		return false, err
	}
	dir := ReceiptDir(dataDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	found := false
	for _, e := range entries {
		m := receiptName.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		path := filepath.Join(dir, e.Name())
		ns, _ := strconv.ParseInt(m[2], 10, 64)
		if age := now.Sub(time.Unix(0, ns)); age > ReceiptTTL || age < -time.Minute {
			_ = os.Remove(path)
			continue
		}
		if !found && m[1] == key && os.Remove(path) == nil {
			found = true
		}
	}
	return found, nil
}

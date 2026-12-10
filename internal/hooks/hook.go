package hooks

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/vukappa4/whatsapp-mcp/internal/config"
	"github.com/vukappa4/whatsapp-mcp/internal/useracl"
)

// decodeInput reads the hook's JSON input, skipping a UTF-8 byte order mark:
// Windows PowerShell 5.1 prepends one when it pipes text with $OutputEncoding UTF-8.
// raw is the input as read, for a lenient look at a session id.
func decodeInput(r io.Reader, v any) (raw []byte, err error) {
	raw, err = io.ReadAll(io.LimitReader(bufio.NewReader(r), 4<<20))
	if err != nil {
		return raw, err
	}
	return raw, json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xEF\xBB\xBF")), v)
}

// FlagTTL is how long a send intent stays valid without a new prompt.
const FlagTTL = 2 * time.Hour

// PreToolBudget bounds each lookup of the PreToolUse hook: past it the hook
// asks, or in a scheduled run with nobody present denies. The wait for a
// scheduled run's file (RunWaitFor) leaves the hook's worst case at least
// 3 s under its registered timeout.
const PreToolBudget = 4 * time.Second

// PreToolMatcher is the PreToolUse matcher registered for the gate: every
// tool of every MCP server whose name contains "whatsapp" in any case. The
// hook itself decides which of them it gates (gatedTool), so a new tool is
// gated without a new matcher. Matchers are case-sensitive regular
// expressions, so the name is spelled letter by letter in both cases.
const PreToolMatcher = `mcp__[A-Za-z0-9_-]*[Ww][Hh][Aa][Tt][Ss][Aa][Pp][Pp][A-Za-z0-9_-]*__.*`

// FirstPreToolMatcher is the matcher the first release registered: the send
// tools and the history request only. A settings file setup-claude has not
// rewritten since still carries it, so an acting tool outside its range
// runs ungated there: the daemon runs such a tool only on a gate receipt
// for the call (NeedsReceipt).
const FirstPreToolMatcher = `mcp__[A-Za-z0-9_-]*[Ww][Hh][Aa][Tt][Ss][Aa][Pp][Pp][A-Za-z0-9_-]*__(whatsapp_send_.*|whatsapp_request_history|send_message|send_file|send_audio_message)`

// ReadTools are the tools that only read: the gate lets them through, and
// setup-claude allows them without a prompt. Every other tool of a server
// named like whatsapp is gated, an unknown one included.
var ReadTools = []string{
	"whatsapp_status", "whatsapp_list_chats", "whatsapp_read_chat",
	"whatsapp_search_people", "whatsapp_search_messages", "whatsapp_get_media",
}

// legacyTools are the send tools of the old Python server.
var legacyTools = map[string]bool{"send_message": true, "send_file": true, "send_audio_message": true}

// gatedTool splits an MCP tool name (mcp__<server>__<tool>) and reports
// whether the gate checks it: every tool of a server whose name contains
// "whatsapp" (prod, dev or the legacy bridge) that is not one of ReadTools.
func gatedTool(name string) (server, tool string, gated bool) {
	rest, ok := strings.CutPrefix(name, "mcp__")
	i := strings.LastIndex(rest, "__")
	if !ok || i < 0 || !strings.Contains(strings.ToLower(rest[:i]), "whatsapp") {
		return "", "", false
	}
	server, tool = rest[:i], rest[i+2:]
	return server, tool, !slices.Contains(ReadTools, tool)
}

// Gates reports whether the gate checks the MCP tool name
// (mcp__<server>__<tool>) rather than letting it pass.
func Gates(name string) bool {
	_, _, gated := gatedTool(name)
	return gated
}

// recipientTool reports whether the gate checks the tool's recipient
// against the user's prompt: the send tools and the history request. The
// gate asks for any other gated tool in a session with a person, and
// denies it in a scheduled run with nobody present.
func recipientTool(tool string) bool {
	return strings.HasPrefix(tool, "whatsapp_send_") || tool == "whatsapp_request_history" || legacyTools[tool]
}

// DefaultDir is <AppDir>/hooks, shared by every profile.
func DefaultDir() (string, error) {
	root, err := config.AppDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "hooks"), nil
}

// promptInput is the part of the UserPromptSubmit input the hook reads.
type promptInput struct {
	SessionID string `json:"session_id"`
	Prompt    string `json:"prompt"`
}

// toolInput is the part of the PreToolUse input the hook reads.
type toolInput struct {
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	ToolUseID      string          `json:"tool_use_id"`
	PermissionMode string          `json:"permission_mode"`
}

var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

// flagPath maps a session id to its flag file; ids that are not plain
// file names are hashed.
func flagPath(dir, session string) string {
	if !safeID.MatchString(session) {
		sum := sha256.Sum256([]byte(session))
		session = "h" + hex.EncodeToString(sum[:16])
	}
	return filepath.Join(dir, session)
}

// flag is the content of a session's flag file: when the user's prompt asked
// to send, and that prompt folded to words, so the PreToolUse hook can check
// that the recipient and the file were named in it.
type flag struct {
	At     int64  `json:"at"`
	Prompt string `json:"prompt"`
}

// maxPromptWords caps the prompt stored in a flag.
const maxPromptWords = 20000

var reSessionID = regexp.MustCompile(`"session_id"\s*:\s*"([^"\\]{1,200})"`)

// PromptOptions is what the UserPromptSubmit hook reads besides its input.
type PromptOptions struct {
	Scheduled bool // CLAUDE_CODE_HOST_SCHEDULED_RUN=1: Claude Desktop started this session for a scheduled task
}

// UserPrompt handles UserPromptSubmit: it writes the session's flag (the
// time and the folded prompt, readable by the user only) when the prompt
// asks to send, and removes it otherwise. The first prompt of a session
// Claude Desktop started for a scheduled task is the task's SKILL.md, not
// the user's words, also when the user started the run by hand: it removes
// the flag; later prompts there are typed by a person. Any
// failure removes the flag when the session is known, even from input that
// is not valid JSON: an old intent never survives a prompt. It never writes
// to stdout: Claude Code adds a UserPromptSubmit hook's stdout to the context.
func UserPrompt(stdin io.Reader, dir string, now time.Time, opts PromptOptions) error {
	var in promptInput
	raw, err := decodeInput(stdin, &in)
	if err != nil {
		if m := reSessionID.FindSubmatch(raw); m != nil {
			_ = os.Remove(flagPath(dir, string(m[1])))
		}
		return fmt.Errorf("read hook input: %w", err)
	}
	if in.SessionID == "" {
		return errors.New("hook input has no session_id")
	}
	path := flagPath(dir, in.SessionID)
	if opts.Scheduled && scheduledPrompt(dir, in.SessionID, now) {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	err = writeFlag(dir, path, in.Prompt, now)
	if err != nil {
		_ = os.Remove(path) // never keep an old intent
	}
	return err
}

func writeFlag(dir, path, prompt string, now time.Time) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := useracl.Restrict(dir, true); err != nil {
		return fmt.Errorf("restrict %s to the user: %w", dir, err)
	}
	pruneFlags(dir, now)
	if !SendIntent(prompt) {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	ws := words(prompt, true)
	if len(ws) > maxPromptWords {
		ws = ws[:maxPromptWords]
	}
	b, err := json.Marshal(flag{At: now.Unix(), Prompt: strings.Join(ws, " ")})
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := useracl.Restrict(tmp, false); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("restrict %s to the user: %w", tmp, err)
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// pruneFlags removes flags of sessions that have expired. Folders (the
// autosend receipts) are not flags: it leaves them.
func pruneFlags(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if _, ok := readFlag(filepath.Join(dir, e.Name()), now); ok {
			continue
		}
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
}

// readFlag returns the flag when the file exists, parses and was written
// within FlagTTL; anything else (missing, corrupt, old, from the future) is
// no flag.
func readFlag(path string, now time.Time) (flag, bool) {
	var f flag
	b, err := os.ReadFile(path)
	if err != nil || len(b) > 1<<20 || json.Unmarshal(b, &f) != nil || f.At == 0 {
		return flag{}, false
	}
	age := now.Sub(time.Unix(f.At, 0))
	return f, age >= -time.Minute && age <= FlagTTL
}

// preToolOutput is the PreToolUse decision JSON.
type preToolOutput struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// PreToolEnv is what the PreToolUse hook reads besides its input.
type PreToolEnv struct {
	Dir          string        // flag directory, holding the autosend receipts too
	Now          time.Time     // the current time
	Resolver     Resolver      // maps a tool's recipient to the names it is known by
	Scheduled    bool          // CLAUDE_CODE_HOST_SCHEDULED_RUN=1: Claude Desktop started this session for a scheduled task
	DesktopRoots []string      // desktop.Roots
	AppDir       string        // config.AppDir: <AppDir>/<profile> holds data.db and logs/autosend.log
	RunWait      time.Duration // how long to wait for Desktop to save a scheduled run's file (RunWaitFor)
	ClaudeDir    string        // the Claude config folder (CLAUDE_CONFIG_DIR, else ~/.claude): its settings.json gives a task without a mode its mode
}

// PreTool handles PreToolUse. A read tool passes with no output. For a
// gated tool in a session with a person, it stays silent (Claude Code's
// normal permission flow decides) only for a send or history request whose
// recipient the user's last prompt named while asking to send, and
// mentioned the file when the call names one; otherwise it prints an "ask" decision naming
// what to confirm. Input it cannot read, a missing or stale flag, a
// recipient it cannot resolve and a check that overruns PreToolBudget all
// ask: the gate fails closed. In a Desktop scheduled run with nobody
// present it answers "allow" for a text message an approved task sends to
// an approved chat and "deny" for everything else (see decide). It also
// answers "allow" for revoking an autosend approval, and "deny" for an
// autosend approval it cannot show the user. A call that needs a receipt
// (NeedsReceipt) and is not denied leaves one for the daemon.
func PreTool(stdin io.Reader, stdout io.Writer, env PreToolEnv) error {
	var in toolInput
	_, err := decodeInput(stdin, &in)
	if _, _, gated := gatedTool(in.ToolName); err == nil && !gated {
		return nil
	}
	d := decide(in, err, env)
	if err == nil && d.kind != deny {
		leaveReceipt(in, env)
	}
	if d.kind == "" {
		return nil
	}
	var out preToolOutput
	out.HookSpecificOutput.HookEventName = "PreToolUse"
	out.HookSpecificOutput.PermissionDecision = d.kind
	out.HookSpecificOutput.PermissionDecisionReason = d.reason
	return json.NewEncoder(stdout).Encode(out)
}

// leaveReceipt writes the call's receipt into the data folder of the
// profile its server maps to (ProfileOf), when the call needs one and that
// profile exists. A receipt that cannot be written, or a call without a
// tool_use_id, leaves no receipt: the daemon then refuses the call.
func leaveReceipt(in toolInput, env PreToolEnv) {
	server, tool, _ := gatedTool(in.ToolName)
	if env.AppDir == "" || !NeedsReceipt(tool) {
		return
	}
	dataDir := filepath.Join(env.AppDir, ProfileOf(server))
	if fi, err := os.Stat(dataDir); err != nil || !fi.IsDir() {
		return
	}
	_ = WriteReceipt(dataDir, in.ToolUseID, tool, in.ToolInput, env.Now)
}

// toolArgs are the arguments the gate reads from any gated tool.
type toolArgs struct {
	To        string `json:"to"`
	Recipient string `json:"recipient"` // legacy tools
	Chat      string `json:"chat"`      // whatsapp_request_history
	Path      string `json:"path"`
	MediaPath string `json:"media_path"` // legacy tools
}

// askReason returns why the call needs the user's confirmation, "" when it
// does not, and what to confirm ("this send to Marco Rossi (+39...)").
func askReason(in toolInput, inputErr error, env PreToolEnv) (reason, what string) {
	var args toolArgs
	_ = json.Unmarshal(in.ToolInput, &args)
	server, tool, _ := gatedTool(in.ToolName)
	const lead = "WhatsApp: "
	path := firstNonEmpty(args.Path, args.MediaPath)
	if tool != "" && !recipientTool(tool) {
		what = "this " + displayN(tool, 80) + " call"
		if path != "" {
			what += " with the file " + display(filepath.Base(path))
		}
		if inputErr != nil {
			return lead + "the hook could not read this call. Confirm " + what + ".", what
		}
		return lead + displayN(tool, 80) + " is not a read tool: it can act on your account. Confirm " + what + ".", what
	}
	target := args.To
	if target == "" {
		target = args.Recipient
	}
	if tool == "whatsapp_request_history" {
		target = args.Chat
	}
	what = "this send to " + display(target)
	if tool == "whatsapp_request_history" {
		what = "this history request for " + display(target)
	}
	if inputErr != nil || in.SessionID == "" || env.Dir == "" {
		return lead + "the hook could not read this call. Confirm " + what + ".", what
	}
	r, rerr := resolve(env.Resolver, ProfileOf(server), target)
	if rerr == nil && r.Label != "" {
		what = strings.Replace(what, display(target), display(r.Label), 1)
	}
	fl, ok := readFlag(flagPath(env.Dir, in.SessionID), env.Now)
	if !ok {
		return lead + "your last message did not ask to send anything. Confirm " + what + ".", what
	}
	if !flagMatchesTranscript(fl, in.TranscriptPath) {
		return lead + "the send gate did not check your last message (its hook did not run). Confirm " + what + ".", what
	}
	if rerr != nil {
		return lead + "cannot check the recipient " + display(target) + " (" + errText(rerr) + "). Confirm " + what + ".", what
	}
	prompt := strings.Fields(fl.Prompt)
	if !r.NamedIn(prompt) {
		return lead + "your last message does not name " + display(r.Label) +
			" (nicknames are not known to the check). Confirm " + what + ".", what
	}
	// Any call that names a file, not only the file tools, sends that file.
	if path != "" || tool == "whatsapp_send_file" || tool == "send_file" || tool == "send_audio_message" {
		if !FileNamedIn(path, prompt) {
			return lead + "your last message does not mention a file. Confirm sending " + display(filepath.Base(path)) +
				" in " + what + ".", what
		}
	}
	return "", what
}

// resolve runs the resolver within PreToolBudget.
func resolve(res Resolver, profile, target string) (Recipient, error) {
	if res == nil {
		return Recipient{}, errors.New("no resolver")
	}
	ctx, cancel := context.WithTimeout(context.Background(), PreToolBudget)
	defer cancel()
	type result struct {
		r   Recipient
		err error
	}
	done := make(chan result, 1)
	go func() {
		r, err := res.Resolve(ctx, profile, target)
		done <- result{r, err}
	}()
	select {
	case x := <-done:
		return x.r, x.err
	case <-ctx.Done():
		return Recipient{}, errors.New("lookup timed out")
	}
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// display cleans a model-written or sender-chosen value for the permission
// prompt, capped at 80 characters.
func display(s string) string {
	if s = displayN(s, 80); s == "" {
		return "an unnamed recipient"
	}
	return s
}

// displayN cleans s like display, capped at n characters, "" when nothing is left.
func displayN(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:max(n-3, 0)]) + "..." // ASCII: some hosts mangle other characters in a reason
	}
	return s
}

// Package claudecode registers the daemon with Claude Code: the MCP server
// through the claude CLI, and the read-tool allow rules and the send-gate
// hooks in the user's settings.json.
package claudecode

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/vukappa4/whatsapp-mcp/internal/hooks"
)

// PromptTimeout is the timeout, in seconds, of the UserPromptSubmit hook.
const PromptTimeout = 10

// PreToolTimeout is the timeout, in seconds, of the PreToolUse gate. In a
// Desktop scheduled run the gate waits up to 12 s for Desktop to save the
// run's session file, then checks within its budgets: 30 s leaves room. A
// settings file registered with another timeout is stale (Check), so
// setup-claude rewrites it.
const PreToolTimeout = 30

// ConfigDir is Claude Code's user config dir: $CLAUDE_CONFIG_DIR, else ~/.claude.
func ConfigDir() (string, error) {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude"), nil
}

// allowRules are the permission rules allowing server's read tools
// (hooks.ReadTools).
func allowRules(server string) []string {
	out := make([]string, len(hooks.ReadTools))
	for i, t := range hooks.ReadTools {
		out[i] = "mcp__" + server + "__" + t
	}
	return out
}

// hookGroups are the UserPromptSubmit and PreToolUse entries running exe in
// exec form: Claude Code spawns the binary directly, with no shell. Only the
// PreToolUse gate blocks on failure; a failing UserPromptSubmit hook must
// not reject the user's prompts.
func hookGroups(exe string) map[string]*object {
	exe = filepath.ToSlash(exe)
	return map[string]*object{
		"UserPromptSubmit": obj("hooks", []any{
			obj("type", "command", "command", exe, "args", []any{"hook", "user-prompt"}, "timeout", PromptTimeout),
		}),
		"PreToolUse": obj("matcher", hooks.PreToolMatcher, "hooks", []any{
			obj("type", "command", "command", exe, "args", []any{"hook", "pre-tool"}, "timeout", PreToolTimeout, "onFailure", "block"),
		}),
	}
}

// hookEvents fixes the order in which the events are added to a file.
var hookEvents = []string{"UserPromptSubmit", "PreToolUse"}

// Register writes into the settings file at file the allow rules for
// server's read tools and the two hooks running exe. Hooks of an earlier
// registration (any whatsapp-mcp program) are replaced, so every profile
// shares one pair of hooks: the gate serves them all. The rest of the file
// is kept as it was, key order included. A missing file is created.
func Register(file, exe, server string) error {
	return edit(file, func(root *object) error {
		perms, err := root.child("permissions")
		if err != nil {
			return err
		}
		allow, err := perms.list("allow")
		if err != nil {
			return fmt.Errorf("permissions: %w", err)
		}
		for _, r := range allowRules(server) {
			if !slices.Contains(allow, any(r)) {
				allow = append(allow, r)
			}
		}
		perms.set("allow", allow)
		return setHooks(root, exe)
	})
}

// setHooks replaces the hooks of any whatsapp-mcp program with the two
// hooks running exe.
func setHooks(root *object, exe string) error {
	hs, err := root.child("hooks")
	if err != nil {
		return err
	}
	groups := hookGroups(exe)
	for _, ev := range hookEvents {
		l, err := withoutOurHooks(hs, ev)
		if err != nil {
			return err
		}
		hs.set(ev, append(l, groups[ev]))
	}
	return nil
}

// Unregister removes server's allow rules from the settings file at file.
// The hooks are shared by every profile: with keepExe set (another profile
// still installed) they are pointed at keepExe, otherwise every hook of a
// whatsapp-mcp program is removed. Keys left empty by the removal are
// dropped. A missing file is left missing.
func Unregister(file, server, keepExe string) error {
	if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return edit(file, func(root *object) error {
		if v, ok := root.get("permissions"); ok {
			perms, ok := v.(*object)
			if !ok {
				return errors.New(`"permissions" is not an object`)
			}
			allow, err := perms.list("allow")
			if err != nil {
				return fmt.Errorf("permissions: %w", err)
			}
			ours := allowRules(server)
			kept := []any{}
			for _, r := range allow {
				if s, ok := r.(string); !ok || !slices.Contains(ours, s) {
					kept = append(kept, r)
				}
			}
			setOrDrop(perms, "allow", kept)
			if len(perms.keys) == 0 {
				root.del("permissions")
			}
		}
		if keepExe != "" {
			return setHooks(root, keepExe)
		}
		if v, ok := root.get("hooks"); ok {
			hs, ok := v.(*object)
			if !ok {
				return errors.New(`"hooks" is not an object`)
			}
			for _, ev := range append([]string(nil), hs.keys...) {
				l, err := withoutOurHooks(hs, ev)
				if err != nil {
					return err
				}
				setOrDrop(hs, ev, l)
			}
			if len(hs.keys) == 0 {
				root.del("hooks")
			}
		}
		return nil
	})
}

// Check compares the settings file at file with what Register writes for
// exe and server, without changing anything, and describes each
// difference: a hook not as this version registers it (arguments,
// matcher, timeout, failure mode or binary) and a read tool without its
// allow rule. A file without any whatsapp-mcp hook was never registered:
// it has no differences. Allow rules count only when the file has some of
// server's.
func Check(file, exe, server string) ([]string, error) {
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	root, err := parseObject(b)
	if err != nil {
		return nil, fmt.Errorf("%s is not valid JSON: %w", file, err)
	}
	hs, _ := root.vals["hooks"].(*object)
	if hs == nil {
		return nil, nil
	}
	// ours holds, per event, the matcher groups with a whatsapp-mcp hook.
	ours := map[string][]any{}
	for _, ev := range hs.keys {
		l, _ := hs.vals[ev].([]any)
		for _, g := range l {
			group, ok := g.(*object)
			if !ok {
				continue
			}
			inner, _ := group.vals["hooks"].([]any)
			if slices.ContainsFunc(inner, isOurHook) {
				ours[ev] = append(ours[ev], group)
			}
		}
	}
	if len(ours) == 0 {
		return nil, nil
	}
	var drift []string
	want := hookGroups(exe)
	for _, ev := range hookEvents {
		if !slices.ContainsFunc(ours[ev], func(g any) bool { return sameJSON(g, want[ev]) }) {
			drift = append(drift, fmt.Sprintf("the %s hook is not the one this version registers", ev))
		}
	}
	for _, ev := range hs.keys {
		if _, ok := ours[ev]; ok && !slices.Contains(hookEvents, ev) {
			drift = append(drift, fmt.Sprintf("a whatsapp-mcp hook runs on %s, which this version does not use", ev))
		}
	}
	perms, _ := root.vals["permissions"].(*object)
	var allow []any
	if perms != nil {
		allow, _ = perms.vals["allow"].([]any)
	}
	registered := slices.ContainsFunc(allow, func(r any) bool {
		s, _ := r.(string)
		return strings.HasPrefix(s, "mcp__"+server+"__")
	})
	for _, r := range allowRules(server) {
		if registered && !slices.Contains(allow, any(r)) {
			drift = append(drift, "no allow rule for "+r)
		}
	}
	return drift, nil
}

// GateProblem says why the settings file at file does not run the current
// send gate on every tool PreToolMatcher reaches (Gate), "" when it does.
func GateProblem(file string) string {
	_, problem := Gate(file)
	return problem
}

// Gate reads the send gate the settings file at file registers: the
// program its whatsapp-mcp PreToolUse hook runs with "hook pre-tool" and
// "onFailure": "block" under PreToolMatcher, or why there is none (no
// file, no such hook, or one under an earlier matcher, which reaches fewer
// tools). It only reads.
func Gate(file string) (exe, problem string) {
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return "", file + " does not exist"
	}
	if err != nil {
		return "", "cannot read " + file + ": " + err.Error()
	}
	root, err := parseObject(b)
	if err != nil {
		return "", file + " is not valid JSON"
	}
	hs, _ := root.vals["hooks"].(*object)
	var groups []any
	if hs != nil {
		groups, _ = hs.vals["PreToolUse"].([]any)
	}
	registered := false
	for _, g := range groups {
		group, _ := g.(*object)
		if group == nil {
			continue
		}
		inner, _ := group.vals["hooks"].([]any)
		for _, h := range inner {
			o, _ := h.(*object)
			if o == nil || !isOurHook(o) {
				continue
			}
			args, _ := o.vals["args"].([]any)
			if len(args) != 2 || args[0] != "hook" || args[1] != "pre-tool" {
				continue
			}
			registered = true
			if cmd, _ := o.vals["command"].(string); group.vals["matcher"] == hooks.PreToolMatcher && o.vals["onFailure"] == "block" {
				return cmd, ""
			}
		}
	}
	if !registered {
		return "", file + " registers no send gate"
	}
	return "", file + " registers an older send gate"
}

// sameJSON reports whether two values encode to the same JSON, whatever
// the key order.
func sameJSON(a, b any) bool {
	var va, vb any
	ea, err := encode(a)
	if err != nil || json.Unmarshal(ea, &va) != nil {
		return false
	}
	eb, err := encode(b)
	if err != nil || json.Unmarshal(eb, &vb) != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

// withoutOurHooks is the event's list of matcher groups with every hook
// running whatsapp-mcp taken out, and groups left with no hooks dropped.
func withoutOurHooks(hs *object, ev string) ([]any, error) {
	l, err := hs.list(ev)
	if err != nil {
		return nil, fmt.Errorf("hooks: %w", err)
	}
	out := []any{}
	for _, g := range l {
		group, ok := g.(*object)
		if !ok {
			out = append(out, g)
			continue
		}
		inner, err := group.list("hooks")
		if err != nil {
			return nil, fmt.Errorf("hooks.%s: %w", ev, err)
		}
		kept := []any{}
		for _, h := range inner {
			if !isOurHook(h) {
				kept = append(kept, h)
			}
		}
		if len(kept) == 0 && len(inner) > 0 {
			continue
		}
		if len(kept) != len(inner) {
			group.set("hooks", kept)
		}
		out = append(out, group)
	}
	return out, nil
}

// Registers reports whether the settings file at file registers server
// with exe: a whatsapp-mcp hook that runs exe and an allow rule for one of
// server's tools. Any other registration, such as another profile's alone
// or another copy of the program, is not this one. It only reads.
func Registers(file, exe, server string) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	root, err := parseObject(b)
	if err != nil {
		return false
	}
	perms, _ := root.vals["permissions"].(*object)
	var allow []any
	if perms != nil {
		allow, _ = perms.vals["allow"].([]any)
	}
	if !slices.ContainsFunc(allow, func(r any) bool {
		s, _ := r.(string)
		return strings.HasPrefix(s, "mcp__"+server+"__")
	}) {
		return false
	}
	hs, _ := root.vals["hooks"].(*object)
	if hs == nil {
		return false
	}
	for _, ev := range hs.keys {
		l, _ := hs.vals[ev].([]any)
		for _, g := range l {
			group, _ := g.(*object)
			if group == nil {
				continue
			}
			inner, _ := group.vals["hooks"].([]any)
			for _, h := range inner {
				if isOurHook(h) && samePath(hookProgram(h), exe) {
					return true
				}
			}
		}
	}
	return false
}

// samePath compares two program paths, ignoring case where the file
// system does and the slash style.
func samePath(a, b string) bool {
	a, b = filepath.Clean(filepath.FromSlash(a)), filepath.Clean(filepath.FromSlash(b))
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// hookProgram is the program a hook runs, in exec form or as the first
// word of a shell command line; "" when it has no command.
func hookProgram(h any) string {
	o, ok := h.(*object)
	if !ok {
		return ""
	}
	v, _ := o.get("command")
	cmd, _ := v.(string)
	prog := strings.TrimSpace(cmd)
	if _, exec := o.get("args"); !exec {
		prog = firstWord(prog)
	}
	return prog
}

// isOurHook reports whether a hook runs the program whatsapp-mcp(.exe), in
// exec form or as the first word of a shell command line.
func isOurHook(h any) bool {
	base := strings.ToLower(path.Base(strings.ReplaceAll(hookProgram(h), `\`, "/")))
	return base == "whatsapp-mcp" || base == "whatsapp-mcp.exe"
}

// firstWord is the program of a shell command line: up to the closing quote
// when it starts with one, else up to the first space.
func firstWord(s string) string {
	if s != "" && (s[0] == '"' || s[0] == '\'') {
		if i := strings.IndexByte(s[1:], s[0]); i >= 0 {
			return s[1 : i+1]
		}
		return s[1:]
	}
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i]
	}
	return s
}

// edit applies change to the settings file and writes it back through a
// temporary file, so a failure never leaves it half written. A file that is
// not valid JSON is not touched.
func edit(file string, change func(*object) error) error {
	// A symlinked settings file (dotfiles) is written through its target.
	if target, err := filepath.EvalSymlinks(file); err == nil {
		file = target
	}
	b, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	root, err := parseObject(b)
	if err != nil {
		return fmt.Errorf("%s is not valid JSON, not changed: %w", file, err)
	}
	if err := change(root); err != nil {
		return fmt.Errorf("%s: %w; not changed", file, err)
	}
	out, err := encode(root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), filepath.Base(file)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	// CreateTemp makes the file 0600: a rewrite keeps the file's own mode.
	if fi, err := os.Stat(file); err == nil {
		if err := tmp.Chmod(fi.Mode().Perm()); err != nil {
			tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}

func setOrDrop(o *object, k string, l []any) {
	if len(l) == 0 {
		o.del(k)
		return
	}
	o.set(k, l)
}

// GateTimeout reads the timeout of the PreToolUse gate registered in the
// settings file at file: the hook entry whose args are "hook pre-tool", the
// shortest when there are several. A file without one is an error.
func GateTimeout(file string) (time.Duration, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, err
	}
	root, err := parseObject(b)
	if err != nil {
		return 0, err
	}
	hs, _ := root.vals["hooks"].(*object)
	if hs == nil {
		return 0, errors.New("no hooks")
	}
	groups, _ := hs.vals["PreToolUse"].([]any)
	best := time.Duration(-1)
	for _, g := range groups {
		group, _ := g.(*object)
		if group == nil {
			continue
		}
		inner, _ := group.vals["hooks"].([]any)
		for _, h := range inner {
			o, _ := h.(*object)
			if o == nil {
				continue
			}
			args, _ := o.vals["args"].([]any)
			if len(args) != 2 || args[0] != "hook" || args[1] != "pre-tool" {
				continue
			}
			n, _ := o.vals["timeout"].(json.Number)
			secs, err := n.Float64()
			if err != nil || secs <= 0 {
				continue
			}
			if d := time.Duration(secs * float64(time.Second)); best < 0 || d < best {
				best = d
			}
		}
	}
	if best < 0 {
		return 0, errors.New("no PreToolUse gate with a timeout")
	}
	return best, nil
}

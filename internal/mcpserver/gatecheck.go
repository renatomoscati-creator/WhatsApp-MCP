package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vukappa4/whatsapp-mcp/internal/claudecode"
	"github.com/vukappa4/whatsapp-mcp/internal/config"
	"github.com/vukappa4/whatsapp-mcp/internal/hooks"
)

// firstMatcher is the PreToolUse matcher the first release registered, as
// Claude Code applies it to a whole tool name.
var firstMatcher = regexp.MustCompile(`^(?:` + hooks.FirstPreToolMatcher + `)$`)

// needsCurrentGate reports whether the send gate reaches tool only under
// the current matcher: it acts (it is not a read tool) and the first
// release's matcher, which settings setup-claude has not rewritten still
// carry, does not reach it.
func needsCurrentGate(tool string) bool {
	return !slices.Contains(hooks.ReadTools, tool) && !firstMatcher.MatchString("mcp__whatsapp__"+tool)
}

// gateCheckTTL bounds how long an answer is reused while the record and
// the files look unchanged.
const gateCheckTTL = time.Minute

// gateCache holds the last answer of gateProblem, valid while the record,
// every recorded settings file and the hook programs they run keep the
// size and time they had.
type gateCache struct {
	mu   sync.Mutex
	sig  string
	at   time.Time
	why  string
	old  bool     // only hook programs are too old: the settings are current
	dirs []string // the recorded folders
	exes []string // the hook programs their settings run
}

// refuseUngated is the innermost middleware: it refuses a tool only the
// current send gate reaches while a Claude Code settings file the profile
// was registered in carries an older gate, or no folder is recorded. The
// gate would not run on it there, so the call fails closed.
func (s *Server) refuseUngated(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		c, ok := req.(*mcp.CallToolRequest)
		if method != "tools/call" || !ok || c.Params == nil || !needsCurrentGate(c.Params.Name) {
			return next(ctx, method, req)
		}
		if why, old := s.gateProblem(); why != "" {
			fix := fmt.Sprintf("Tell the user to run `whatsapp-mcp setup-claude --profile %s` under every Claude config folder they use, "+
				"then restart Claude Code.", s.Profile)
			if old {
				fix = "Tell the user to update that profile (`whatsapp-mcp update --profile <profile>`), then call again."
			}
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(
				"%s refused: the WhatsApp send gate would not check it, because %s. %s", c.Params.Name, why, fix)}}}, nil
		}
		return next(ctx, method, req)
	}
}

// gateProblem says why some Claude Code settings the profile was
// registered in do not run the current gate, "" when all of them do; old
// reports that only the hook programs they run are too old. It
// rereads them, and probes the hook programs they run, only when one of
// those files changed size or time, or the last answer is older than
// gateCheckTTL.
func (s *Server) gateProblem() (why string, old bool) {
	g := &s.gateCache
	g.mu.Lock()
	defer g.mu.Unlock()
	record := config.ClaudeDirsFile(s.DataDir)
	recordSig := statSig(record)
	sig := recordSig
	for _, d := range g.dirs {
		sig += statSig(filepath.Join(d, "settings.json"))
	}
	for _, exe := range g.exes {
		sig += statSig(exe)
	}
	if sig == g.sig && time.Since(g.at) < gateCheckTTL {
		return g.why, g.old
	}
	// Each file is stated before it is read: a change after the read
	// changes the signature, so it is never hidden by the cache.
	dirs, err := config.LoadClaudeDirs(s.DataDir)
	sig = recordSig
	for _, d := range dirs {
		sig += statSig(filepath.Join(d, "settings.json"))
	}
	var exeSig string
	var exes []string
	settings := false
	switch {
	case err != nil:
		settings = true
		why = "its record of Claude config folders cannot be read (" + err.Error() + ")"
	case len(dirs) == 0:
		settings = true
		why = "setup-claude has recorded no Claude config folder for this profile"
	default:
		var problems []string
		for _, d := range dirs {
			exe, p := claudecode.Gate(filepath.Join(d, "settings.json"))
			if p == "" && !slices.Contains(exes, exe) {
				// Current settings can run an older binary: the hooks run
				// prod's, which may not be updated yet.
				exes = append(exes, exe)
				exeSig += statSig(exe)
				if err := s.probe(exe); err != nil {
					p = err.Error()
				}
			} else if p != "" {
				settings = true
			}
			if p != "" {
				problems = append(problems, p)
			}
		}
		why = strings.Join(problems, "; ")
	}
	old = why != "" && !settings
	g.sig, g.at, g.why, g.old, g.dirs, g.exes = sig+exeSig, time.Now(), why, old, dirs, exes
	return why, old
}

// probe checks that the hook program exe gates a tool it does not know
// (hooks.ProbeGate, or ProbeGate when a test sets it).
func (s *Server) probe(exe string) error {
	if s.ProbeGate != nil {
		return s.ProbeGate(exe)
	}
	return hooks.ProbeGate(exe)
}

// statSig is the path, size and modification time of a file, or its path
// and "missing".
func statSig(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return path + "|missing\n"
	}
	return fmt.Sprintf("%s|%d|%d\n", path, fi.Size(), fi.ModTime().UnixNano())
}

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// claudeDirs is the content of ClaudeDirsFile.
type claudeDirs struct {
	Dirs []string `json:"claude_config_dirs"`
}

// ClaudeDirsFile is <data dir>\claude-dirs.json: the Claude config folders
// setup-claude registered the profile in. install and update re-register
// the hooks there, so the gate in each leaves the receipts the daemon
// needs to run a tool only the current gate reaches.
func ClaudeDirsFile(dataDir string) string { return filepath.Join(dataDir, "claude-dirs.json") }

// LoadClaudeDirs reads the recorded Claude config folders. A missing file
// records none.
func LoadClaudeDirs(dataDir string) ([]string, error) {
	path := ClaudeDirsFile(dataDir)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c claudeDirs
	if err := json.Unmarshal(bytes.TrimPrefix(b, []byte("\xEF\xBB\xBF")), &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c.Dirs, nil
}

// RecordClaudeDir adds dir to the recorded Claude config folders.
func RecordClaudeDir(dataDir, dir string) error {
	return changeClaudeDirs(dataDir, func(dirs []string) []string {
		if slices.ContainsFunc(dirs, func(d string) bool { return SameDir(d, dir) }) {
			return dirs
		}
		return append(dirs, cleanDir(dir))
	})
}

// ForgetClaudeDir takes dir out of the recorded Claude config folders.
func ForgetClaudeDir(dataDir, dir string) error {
	return changeClaudeDirs(dataDir, func(dirs []string) []string {
		return slices.DeleteFunc(dirs, func(d string) bool { return SameDir(d, dir) })
	})
}

// SameDir reports whether two spellings name the same folder: cleaned and
// absolute, in any case on Windows and macOS, whose file systems ignore it.
func SameDir(a, b string) bool {
	a, b = cleanDir(a), cleanDir(b)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func cleanDir(d string) string {
	if abs, err := filepath.Abs(d); err == nil {
		return abs
	}
	return filepath.Clean(d)
}

// changeClaudeDirs rewrites the record through a temporary file, so a
// failure never leaves it half written.
func changeClaudeDirs(dataDir string, change func([]string) []string) error {
	dirs, err := LoadClaudeDirs(dataDir)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(claudeDirs{Dirs: change(dirs)}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dataDir, "claude-dirs.*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), ClaudeDirsFile(dataDir))
}

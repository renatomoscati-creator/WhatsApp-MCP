package config

import (
	"os"
	"path/filepath"
	"testing"
)

// The record keeps each folder once, whatever its spelling, and forgets it.
func TestClaudeDirsRecord(t *testing.T) {
	data := filepath.Join(t.TempDir(), "dev")
	if dirs, err := LoadClaudeDirs(data); err != nil || dirs != nil {
		t.Fatalf("no record: %v %v", dirs, err)
	}
	a, b := filepath.Join(t.TempDir(), ".claude"), filepath.Join(t.TempDir(), ".claude-work")
	for _, d := range []string{a, b, a + string(filepath.Separator), filepath.Join(a, "x", "..")} {
		if err := RecordClaudeDir(data, d); err != nil {
			t.Fatal(err)
		}
	}
	dirs, err := LoadClaudeDirs(data)
	if err != nil || len(dirs) != 2 || !SameDir(dirs[0], a) || !SameDir(dirs[1], b) {
		t.Fatalf("recorded %v %v", dirs, err)
	}
	if err := ForgetClaudeDir(data, a); err != nil {
		t.Fatal(err)
	}
	if dirs, _ := LoadClaudeDirs(data); len(dirs) != 1 || !SameDir(dirs[0], b) {
		t.Fatalf("after forget: %v", dirs)
	}
	if err := ForgetClaudeDir(data, a); err != nil {
		t.Fatalf("forget twice: %v", err)
	}
	if err := os.WriteFile(ClaudeDirsFile(data), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClaudeDirs(data); err == nil {
		t.Fatal("a broken record read as none")
	}
	if err := RecordClaudeDir(data, a); err == nil {
		t.Fatal("a broken record overwritten")
	}
}

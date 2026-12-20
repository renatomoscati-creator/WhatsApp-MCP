package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSetReadOnlyKeepsOtherKeys(t *testing.T) {
	dir := t.TempDir()
	path := SettingsFile(dir)
	if err := os.WriteFile(path, []byte(`{"update_check": false, "send_file_extra_roots": ["/x"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetReadOnly(dir, true); err != nil {
		t.Fatal(err)
	}
	s, err := LoadSettings(dir)
	if err != nil || !s.ReadOnlyOn() || s.UpdateCheckOn() || len(s.SendFileExtraRoots) != 1 {
		t.Fatalf("%+v %v", s, err)
	}
	if err := SetReadOnly(dir, false); err != nil {
		t.Fatal(err)
	}
	if s, _ := LoadSettings(dir); s.ReadOnlyOn() || s.UpdateCheckOn() {
		t.Fatalf("%+v", s)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestSetReadOnlyCreatesFileAndRefusesGarbage(t *testing.T) {
	dir := t.TempDir()
	if err := SetReadOnly(dir, true); err != nil {
		t.Fatal(err)
	}
	if s, err := LoadSettings(dir); err != nil || !s.ReadOnlyOn() {
		t.Fatalf("%+v %v", s, err)
	}
	if err := os.WriteFile(SettingsFile(dir), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetReadOnly(dir, false); err == nil {
		t.Fatal("garbage config.json was overwritten")
	}
	if b, _ := os.ReadFile(SettingsFile(dir)); string(b) != "not json" {
		t.Fatalf("file changed: %s", b)
	}
}

func TestSetReadOnlyOnNullFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(SettingsFile(dir), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetReadOnly(dir, true); err != nil {
		t.Fatal(err)
	}
	if s, err := LoadSettings(dir); err != nil || !s.ReadOnlyOn() {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestLoadReadOnlyIsLenient(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(SettingsFile(dir), []byte(`{"read_only": true, "typo": 1}`), 0o600)
	if on, err := LoadReadOnly(dir); err != nil || !on {
		t.Fatalf("%v %v", on, err)
	}
	os.WriteFile(SettingsFile(dir), []byte(`{oops`), 0o600)
	if _, err := LoadReadOnly(dir); err == nil {
		t.Fatal("garbage read as a value")
	}
}

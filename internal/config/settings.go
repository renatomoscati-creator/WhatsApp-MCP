package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Settings are the optional user settings of a profile, read from
// <data dir>\config.json. A missing file means the defaults.
type Settings struct {
	// SendFileRoots replaces the folders whatsapp_send_file may read from
	// (absolute paths). Empty keeps the defaults.
	SendFileRoots []string `json:"send_file_roots,omitempty"`
	// SendFileExtraRoots adds folders to the default (or replaced) list.
	SendFileExtraRoots []string `json:"send_file_extra_roots,omitempty"`
	// UpdateCheck false stops the daemon's daily question to GitHub for a
	// newer release. Unset or true keeps it.
	UpdateCheck *bool `json:"update_check,omitempty"`
	// ReadOnly true makes the daemon list and run only the read tools. Unset
	// or false allows sending. The daemon reads it on every request.
	ReadOnly *bool `json:"read_only,omitempty"`
	// Pacing overrides the anti-ban pacing defaults (internal/pacing).
	Pacing *PacingSettings `json:"pacing,omitempty"`
}

// PacingSettings override the pacing limits; a zero or missing field keeps
// the default.
type PacingSettings struct {
	MinGapSeconds  float64 `json:"min_gap_seconds,omitempty"`
	MaxGapSeconds  float64 `json:"max_gap_seconds,omitempty"`
	PerMinute      int     `json:"per_minute,omitempty"`
	PerHour        int     `json:"per_hour,omitempty"`
	NewChatsPerDay int     `json:"new_chats_per_day,omitempty"`
	// Typing false turns the "composing" simulation off.
	Typing *bool `json:"typing,omitempty"`
}

// ReadOnlyOn reports whether sending is turned off.
func (s Settings) ReadOnlyOn() bool { return s.ReadOnly != nil && *s.ReadOnly }

// LoadReadOnly returns read_only, leniently: a config.json with a bad key
// elsewhere still gives its read_only. It fails only when the file cannot be
// read or is not JSON.
func LoadReadOnly(dataDir string) (bool, error) {
	st, err := LoadSettings(dataDir)
	if err == nil {
		return st.ReadOnlyOn(), nil
	}
	b, rerr := os.ReadFile(SettingsFile(dataDir))
	if rerr != nil {
		return false, err
	}
	var l struct {
		ReadOnly *bool `json:"read_only"`
	}
	if json.Unmarshal(bytes.TrimPrefix(b, []byte("\xEF\xBB\xBF")), &l) != nil {
		return false, err
	}
	return l.ReadOnly != nil && *l.ReadOnly, nil
}

// SetReadOnly sets read_only in <dataDir>\config.json, keeping every other
// key, and replaces the file atomically (temp file, then rename). A file that
// is not a JSON object is an error and stays untouched.
func SetReadOnly(dataDir string, on bool) error {
	path := SettingsFile(dataDir)
	raw := map[string]json.RawMessage{}
	mode := fs.FileMode(0o600)
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if st, err := os.Stat(path); err == nil {
			mode = st.Mode().Perm()
		}
		if err := json.Unmarshal(bytes.TrimPrefix(b, []byte("\xEF\xBB\xBF")), &raw); err != nil {
			return fmt.Errorf("%s is not a JSON object, left unchanged: %w", path, err)
		}
	}
	if raw == nil { // the file holds null
		raw = map[string]json.RawMessage{}
	}
	raw["read_only"] = json.RawMessage(fmt.Sprint(on))
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dataDir, "config-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(out, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// UpdateCheckOn reports whether the daemon may ask GitHub for a newer release.
func (s Settings) UpdateCheckOn() bool { return s.UpdateCheck == nil || *s.UpdateCheck }

// SettingsFile is <data dir>\config.json.
func SettingsFile(dataDir string) string { return filepath.Join(dataDir, "config.json") }

// LoadSettings reads <dataDir>\config.json. Unknown fields and relative
// paths are errors: a typo must not silently fall back to the defaults.
func LoadSettings(dataDir string) (Settings, error) {
	var s Settings
	path := SettingsFile(dataDir)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(b, []byte("\xEF\xBB\xBF"))))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Settings{}, fmt.Errorf("%s: %w", path, err)
	}
	// Decode stops after the first value: a stray brace would hide the rest.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Settings{}, fmt.Errorf("%s: unexpected content after the settings object", path)
	}
	for _, list := range [][]string{s.SendFileRoots, s.SendFileExtraRoots} {
		for _, r := range list {
			if !filepath.IsAbs(r) {
				return Settings{}, fmt.Errorf("%s: send-file folder %q is not an absolute path", path, r)
			}
		}
	}
	return s, nil
}

package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

const (
	DefaultWindowWidth  = 1280
	DefaultWindowHeight = 800
	DefaultSidebarWidth = 256
	DefaultListWidth    = 340

	MinWindowWidth  = 720
	MinWindowHeight = 480
	MinSidebarWidth = 200
	MaxSidebarWidth = 420
	MinListWidth    = 240
	MaxListWidth    = 540

	ThemeSystem = "system"
	ThemeLight  = "light"
	ThemeDark   = "dark"
)

// LayoutPrefs stores pure window, pane layout, and appearance preferences (persisted as JSON,
// independent of the account database).
type LayoutPrefs struct {
	WindowX          *int   `json:"window_x,omitempty"`
	WindowY          *int   `json:"window_y,omitempty"`
	WindowWidth      int    `json:"window_width"`
	WindowHeight     int    `json:"window_height"`
	SidebarWidth     int    `json:"sidebar_width"`
	ListWidth        int    `json:"list_width"`
	SidebarCollapsed bool   `json:"sidebar_collapsed"`
	ThemeMode        string `json:"theme_mode,omitempty"` // "system" | "light" | "dark"
}

// DefaultLayoutPrefs returns the recommended initial dimensions from design 0002.
func DefaultLayoutPrefs() LayoutPrefs {
	return LayoutPrefs{
		WindowWidth:      DefaultWindowWidth,
		WindowHeight:     DefaultWindowHeight,
		SidebarWidth:     DefaultSidebarWidth,
		ListWidth:        DefaultListWidth,
		SidebarCollapsed: false,
		ThemeMode:        ThemeSystem,
	}
}

// NormalizeThemeMode clamps arbitrary strings to "system", "light", or "dark".
func NormalizeThemeMode(mode string) string {
	switch mode {
	case ThemeLight, ThemeDark, ThemeSystem:
		return mode
	default:
		return ThemeSystem
	}
}

// Normalize clamps layout dimensions and theme mode to safe ranges.
func (p *LayoutPrefs) Normalize() {
	if p.WindowWidth < MinWindowWidth {
		p.WindowWidth = DefaultWindowWidth
	}
	if p.WindowHeight < MinWindowHeight {
		p.WindowHeight = DefaultWindowHeight
	}
	if p.SidebarWidth < MinSidebarWidth || p.SidebarWidth > MaxSidebarWidth {
		p.SidebarWidth = DefaultSidebarWidth
	}
	if p.ListWidth < MinListWidth || p.ListWidth > MaxListWidth {
		p.ListWidth = DefaultListWidth
	}
	p.ThemeMode = NormalizeThemeMode(p.ThemeMode)
}

// ConfigDir returns the application configuration directory.
// Respects MAILO_CONFIG_DIR for isolated testing and clean-profile verification.
func ConfigDir() (string, error) {
	if override := os.Getenv("MAILO_CONFIG_DIR"); override != "" {
		if err := os.MkdirAll(override, 0o700); err != nil {
			return "", err
		}
		return override, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "Mailo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// PrefsStore manages LayoutPrefs stored in a JSON file.
type PrefsStore struct {
	mu   sync.Mutex
	path string
}

// NewPrefsStore creates a PrefsStore backed by <dir>/prefs.json.
func NewPrefsStore(dir string) *PrefsStore {
	return &PrefsStore{
		path: filepath.Join(dir, "prefs.json"),
	}
}

// Path returns the underlying prefs file path.
func (s *PrefsStore) Path() string {
	return s.path
}

// Load reads LayoutPrefs from disk, returning defaults if the file does not exist.
func (s *PrefsStore) Load() (LayoutPrefs, error) {
	p := DefaultLayoutPrefs()
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return p, nil
		}
		return p, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return DefaultLayoutPrefs(), err
	}
	p.Normalize()
	return p, nil
}

// Save atomically persists LayoutPrefs with 0600 permissions.
func (s *PrefsStore) Save(p LayoutPrefs) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.Normalize()
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, "prefs-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

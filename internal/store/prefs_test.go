package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrefsStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	ps := NewPrefsStore(dir)

	// Missing file returns defaults.
	got, err := ps.Load()
	if err != nil {
		t.Fatalf("Load missing prefs: %v", err)
	}
	if got.WindowWidth != DefaultWindowWidth || got.WindowHeight != DefaultWindowHeight ||
		got.SidebarWidth != DefaultSidebarWidth || got.ListWidth != DefaultListWidth ||
		got.SidebarCollapsed {
		t.Fatalf("unexpected default prefs: %+v", got)
	}

	x, y := 120, 95
	want := LayoutPrefs{
		WindowX:          &x,
		WindowY:          &y,
		WindowWidth:      1440,
		WindowHeight:     900,
		SidebarWidth:     240,
		ListWidth:        380,
		SidebarCollapsed: true,
	}
	if err := ps.Save(want); err != nil {
		t.Fatalf("Save prefs: %v", err)
	}

	info, err := os.Stat(ps.Path())
	if err != nil {
		t.Fatalf("Stat prefs: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 permissions, got %04o", perm)
	}

	reloaded, err := ps.Load()
	if err != nil {
		t.Fatalf("Load saved prefs: %v", err)
	}
	if reloaded.WindowX == nil || *reloaded.WindowX != x || reloaded.WindowY == nil || *reloaded.WindowY != y {
		t.Fatalf("window position not restored: %+v", reloaded)
	}
	if reloaded.WindowWidth != want.WindowWidth || reloaded.WindowHeight != want.WindowHeight ||
		reloaded.SidebarWidth != want.SidebarWidth || reloaded.ListWidth != want.ListWidth ||
		reloaded.SidebarCollapsed != want.SidebarCollapsed {
		t.Fatalf("reloaded prefs mismatch: got %+v, want %+v", reloaded, want)
	}
}

func TestPrefsStoreNormalizesCorruptValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "prefs.json")
	if err := os.WriteFile(path, []byte(`{"window_width":10,"window_height":5,"sidebar_width":9999,"list_width":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ps := NewPrefsStore(dir)
	got, err := ps.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.WindowWidth != DefaultWindowWidth || got.WindowHeight != DefaultWindowHeight ||
		got.SidebarWidth != DefaultSidebarWidth || got.ListWidth != DefaultListWidth {
		t.Fatalf("expected clamped defaults, got %+v", got)
	}
}

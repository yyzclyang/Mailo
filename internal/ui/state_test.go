package ui

import (
	"testing"

	mygoui "github.com/egoist/mygo/ui"
	"mailo/internal/store"
)

func TestPendingNewEmailsAddFiveRemoveTwoAndFlush(t *testing.T) {
	st := NewPrototypeState(store.DefaultLayoutPrefs())
	inbox := st.CurrentFolder()
	initialCount := len(inbox.Emails)
	initialUnread := inbox.UnreadCount

	// Simulate browsing history (atTop == false): receive 5 new emails.
	added := st.SimulateIncomingFive(false)
	if len(added) != 5 {
		t.Fatalf("expected 5 added emails, got %d", len(added))
	}
	if len(st.PendingNew) != 5 {
		t.Fatalf("expected 5 pending emails, got %d", len(st.PendingNew))
	}
	// Visible list must NOT shift while browsing history.
	if len(inbox.Emails) != initialCount {
		t.Fatalf("visible list changed while browsing history: got %d, want %d", len(inbox.Emails), initialCount)
	}
	// Sidebar/menu bar unread count must update immediately.
	if inbox.UnreadCount != initialUnread+5 {
		t.Fatalf("unread count did not update immediately: got %d, want %d", inbox.UnreadCount, initialUnread+5)
	}

	// Remove 2 of the 5 pending emails -> banner must drop to 3, unread count drops by 2.
	removed := st.SimulateRemoveTwoPending()
	if removed != 2 {
		t.Fatalf("expected 2 removed, got %d", removed)
	}
	if len(st.PendingNew) != 3 {
		t.Fatalf("expected 3 pending emails after removing 2, got %d", len(st.PendingNew))
	}
	if inbox.UnreadCount != initialUnread+3 {
		t.Fatalf("unread count mismatch after removal: got %d, want %d", inbox.UnreadCount, initialUnread+3)
	}

	// Click banner / scroll to top -> inserts 3 emails and clears pending banner.
	flushed := st.FlushPendingNew()
	if flushed != 3 || len(st.PendingNew) != 0 {
		t.Fatalf("flush failed: flushed=%d pending=%d", flushed, len(st.PendingNew))
	}
	if len(inbox.Emails) != initialCount+3 {
		t.Fatalf("expected %d emails after flush, got %d", initialCount+3, len(inbox.Emails))
	}
}

func TestStaleAsyncBodyRejectedAfterRapidAccountSwitch(t *testing.T) {
	st := NewPrototypeState(store.DefaultLayoutPrefs())
	firstEmail := st.VisibleEmails()[3] // simulated 900ms delayed email
	gen1 := st.BeginSelectEmail(firstEmail)

	if !st.CanCommitBody(gen1, firstEmail.Key) {
		t.Fatalf("expected gen1 to be valid before switch")
	}

	// User rapidly switches to account 2 (⌘2).
	if !st.SelectAccountByIndex(1) {
		t.Fatalf("expected switch to second account")
	}
	if st.SelectedEmailKey != "" {
		t.Fatalf("expected selection cleared after account switch")
	}
	// Late body from account 1 must be rejected.
	if st.CanCommitBody(gen1, firstEmail.Key) {
		t.Fatalf("stale body from previous account should be rejected")
	}
}

func TestPauseDisablesReadToggleAndExcludesFromMenuBar(t *testing.T) {
	st := NewPrototypeState(store.DefaultLayoutPrefs())
	acc0 := st.Accounts[0]
	acc1 := st.Accounts[1]

	// Pause account 0, mute menu bar notification for account 1.
	acc0.Enabled = false
	acc1.NotifyBadge = false

	if total := st.MenuBarUnreadTotal(); total != 0 {
		t.Fatalf("expected menu bar total 0 when one paused and one muted, got %d", total)
	}

	// Selecting an email in paused account 0 and attempting ⌘⇧U must be ignored.
	m := st.VisibleEmails()[0]
	wasUnread := m.Unread
	st.BeginSelectEmail(m)
	if st.ToggleSelectedRead() {
		t.Fatalf("ToggleSelectedRead should be disabled on paused account")
	}
	if m.Unread != wasUnread {
		t.Fatalf("unread state should not change while paused")
	}

	// Account 1 (enabled, muted) can still receive new emails.
	st.SelectAccount(acc1.ID)
	before := acc1.Inbox().UnreadCount
	st.SimulateIncomingFive(true)
	if acc1.Inbox().UnreadCount != before+5 {
		t.Fatalf("muted enabled account should continue receiving emails")
	}
	if st.MenuBarUnreadTotal() != 0 {
		t.Fatalf("muted account should stay excluded from menu bar total")
	}
}

func TestReorderAccounts(t *testing.T) {
	st := NewPrototypeState(store.DefaultLayoutPrefs())
	id0, id1 := st.Accounts[0].ID, st.Accounts[1].ID
	if !st.ReorderAccount(0, 2) {
		t.Fatalf("expected ReorderAccount(0, 2) to succeed")
	}
	if st.Accounts[0].ID != id1 || st.Accounts[1].ID != id0 {
		t.Fatalf("unexpected account order: %s, %s", st.Accounts[0].ID, st.Accounts[1].ID)
	}
}

func TestPrototypeViewRendersCleanly(t *testing.T) {
	ps := store.NewPrefsStore(t.TempDir())
	app := NewPrototypeApp(ps)

	// Render default 3-pane desktop layout (1280x800).
	img := mygoui.Render(app.view, 1280, 800, 1)
	if img == nil || img.Bounds().Dx() != 1280 || img.Bounds().Dy() != 800 {
		t.Fatalf("unexpected rendered image bounds: %v", img)
	}

	// Render with an email selected (plain text) and pending banner active.
	app.state.SimulateIncomingFive(false)
	app.selectEmail(app.state.VisibleEmails()[2])
	img2 := mygoui.Render(app.view, 1280, 800, 1)
	if img2 == nil {
		t.Fatalf("expected non-nil render with selected email and pending banner")
	}

	// Render with sidebar collapsed + settings modal open (both tabs).
	app.state.Prefs.SidebarCollapsed = true
	app.state.SettingsOpen = true
	app.settings.Tab = "accounts"
	app.settings.AddOpen = true
	img3 := mygoui.Render(app.view, 900, 680, 1)
	if img3 == nil {
		t.Fatalf("expected non-nil render with accounts settings modal")
	}

	app.settings.Tab = "network"
	img4 := mygoui.Render(app.view, 900, 680, 1)
	if img4 == nil {
		t.Fatalf("expected non-nil render with network settings modal")
	}

	app.settings.Tab = "cache"
	img5 := mygoui.Render(app.view, 900, 680, 1)
	if img5 == nil {
		t.Fatalf("expected non-nil render with cache settings modal")
	}
}

func TestProductionEmptyStateAndFourProviderFormsRender(t *testing.T) {
	dir := t.TempDir()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	app := NewApp(store.NewPrefsStore(dir), db, nil, nil)
	if len(app.state.Accounts) != 0 {
		t.Fatalf("expected clean empty state on blank production DB, got %d accounts", len(app.state.Accounts))
	}
	if img := mygoui.Render(app.view, 1280, 800, 1); img == nil {
		t.Fatalf("expected empty-state render to succeed")
	}

	app.state.SettingsOpen = true
	app.settings.Tab = "accounts"
	app.settings.AddOpen = true
	for _, prov := range []string{"qq", "163", "gmail", "outlook"} {
		app.settings.AddProvider = prov
		if img := mygoui.Render(app.view, 1000, 720, 1); img == nil {
			t.Fatalf("expected add-account render for provider %q to succeed", prov)
		}
	}
}

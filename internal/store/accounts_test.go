package store

import (
	"errors"
	"os"
	"strings"
	"testing"

	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

func TestAccountsAndProxiesPersistenceIsolationAndReset(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()

	db, err := OpenDB(dir)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}

	// Verify DB file permissions are 0600.
	info, err := os.Stat(db.Path())
	if err != nil {
		t.Fatalf("Stat db: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected db mode 0600, got %04o", perm)
	}

	// Save global proxy with AllowRemoteImages=true and a secret password.
	gp, urlChanged, err := db.SaveProxy(ProxyRecord{
		ID:                GlobalProxyID,
		Scope:             "global",
		Name:              "本地代理",
		URL:               "socks5://127.0.0.1:1080",
		Username:          "puser",
		AllowRemoteImages: true,
	}, "global-secret-pw", true, secrets)
	if err != nil || urlChanged {
		t.Fatalf("SaveProxy global: %v urlChanged=%v", err, urlChanged)
	}
	if !gp.AllowRemoteImages {
		t.Fatalf("expected AllowRemoteImages=true on initial save")
	}

	// Changing global proxy URL must automatically reset AllowRemoteImages to false!
	gp2, urlChanged, err := db.SaveProxy(ProxyRecord{
		ID:                GlobalProxyID,
		Scope:             "global",
		Name:              "本地代理",
		URL:               "http://127.0.0.1:7890",
		Username:          "puser",
		AllowRemoteImages: true,
	}, "", false, secrets)
	if err != nil {
		t.Fatalf("SaveProxy url change: %v", err)
	}
	if !urlChanged || gp2.AllowRemoteImages {
		t.Fatalf("expected URL change to reset AllowRemoteImages=false, got changed=%v allow=%v", urlChanged, gp2.AllowRemoteImages)
	}

	// Create custom proxy for account 2.
	cp, _, err := db.SaveProxy(ProxyRecord{
		Scope: "custom",
		Name:  "专属代理",
		URL:   "socks5://127.0.0.1:2080",
	}, "custom-secret-pw", true, secrets)
	if err != nil {
		t.Fatalf("SaveProxy custom: %v", err)
	}

	// Add QQ and 163 accounts.
	acc1, _, err := db.AddAccount(AccountRecord{
		Provider:    "qq",
		Email:       "UserA@qq.com",
		Enabled:     true,
		NotifyBadge: true,
		NetworkMode: netx.ModeDirect,
	}, "qq-auth-code", secrets)
	if err != nil {
		t.Fatalf("AddAccount qq: %v", err)
	}

	// Duplicate account (different case) must be rejected and return existing ID.
	_, dupID, err := db.AddAccount(AccountRecord{
		Provider:    "qq",
		Email:       "  usera@qq.com ",
		Enabled:     true,
		NotifyBadge: true,
		NetworkMode: netx.ModeDirect,
	}, "other-code", secrets)
	if !errors.Is(err, ErrDuplicateAccount) || dupID != acc1.ID {
		t.Fatalf("expected ErrDuplicateAccount with id=%s, got id=%s err=%v", acc1.ID, dupID, err)
	}

	acc2, _, err := db.AddAccount(AccountRecord{
		Provider:      "163",
		Email:         "userb@163.com",
		DisplayName:   "工作 163",
		Enabled:       true,
		NotifyBadge:   true,
		NetworkMode:   netx.ModeCustom,
		CustomProxyID: cp.ID,
	}, "163-auth-code", secrets)
	if err != nil {
		t.Fatalf("AddAccount 163: %v", err)
	}

	// Rename then clear restores email; reorder and pause persist across DB reopen.
	if err := db.RenameAccount(acc2.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveAccountOrder([]string{acc2.ID, acc1.ID}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetAccountEnabled(acc1.ID, false); err != nil {
		t.Fatal(err)
	}

	// Confirm secrets NEVER appear in the raw SQLite file!
	rawDB, err := os.ReadFile(db.Path())
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"global-secret-pw", "custom-secret-pw", "qq-auth-code", "163-auth-code"} {
		if strings.Contains(string(rawDB), secret) {
			t.Fatalf("SQLite database leaked secret %q!", secret)
		}
	}

	// Reopen DB to simulate app restart.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := OpenDB(dir)
	if err != nil {
		t.Fatalf("reopen OpenDB: %v", err)
	}
	defer db2.Close()

	list, err := db2.ListAccounts()
	if err != nil || len(list) != 2 {
		t.Fatalf("expected 2 accounts after reopen, got %d err=%v", len(list), err)
	}
	if list[0].ID != acc2.ID || list[0].Label() != "userb@163.com" {
		t.Fatalf("order or cleared display name not restored: %+v", list[0])
	}
	if list[1].ID != acc1.ID || list[1].Enabled {
		t.Fatalf("paused state not persisted across restart: %+v", list[1])
	}

	// Delete acc2: removes acc2, its custom proxy, and both their secrets, while keeping global proxy!
	if err := db2.DeleteAccount(acc2.ID, secrets); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}
	if _, err := secrets.Get(macos.AccountPasswordKey(acc2.ID)); !errors.Is(err, macos.ErrSecretNotFound) {
		t.Fatalf("expected acc2 password deleted from keychain, got %v", err)
	}
	if _, err := secrets.Get(macos.ProxyPasswordKey(cp.ID)); !errors.Is(err, macos.ErrSecretNotFound) {
		t.Fatalf("expected acc2 custom proxy password deleted from keychain, got %v", err)
	}
	if pw, err := secrets.Get(macos.ProxyPasswordKey(GlobalProxyID)); err != nil || pw != "global-secret-pw" {
		t.Fatalf("expected shared global proxy password preserved, got %q err=%v", pw, err)
	}
	if gpAfter, err := db2.GetGlobalProxy(); err != nil || gpAfter == nil {
		t.Fatalf("expected shared global proxy record preserved, got %+v err=%v", gpAfter, err)
	}
}

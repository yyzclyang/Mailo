package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"mailo/internal/mail"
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

	// Changing global proxy URL with blank password must reset AllowRemoteImages AND clear old password.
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
	gpCfgAfterURLChange, err := db.LoadProxyConfig(GlobalProxyID, secrets)
	if err != nil {
		t.Fatalf("LoadProxyConfig after URL change: %v", err)
	}
	if gpCfgAfterURLChange.Password != "" {
		t.Fatalf("expected old proxy password cleared on URL change, got %q", gpCfgAfterURLChange.Password)
	}

	// Now set a fresh password for the new global proxy endpoint.
	if _, _, err := db.SaveProxy(ProxyRecord{
		ID:       GlobalProxyID,
		Scope:    "global",
		Name:     "本地代理",
		URL:      "http://127.0.0.1:7890",
		Username: "puser",
	}, "new-global-secret-pw", true, secrets); err != nil {
		t.Fatalf("SaveProxy new global password: %v", err)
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
	for _, secret := range []string{"global-secret-pw", "new-global-secret-pw", "custom-secret-pw", "qq-auth-code", "163-auth-code"} {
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
	if _, err := secrets.Get(macos.ProxyEndpointPasswordKey(cp.ID, "socks5://127.0.0.1:2080")); !errors.Is(err, macos.ErrSecretNotFound) {
		t.Fatalf("expected acc2 custom proxy endpoint password deleted from keychain, got %v", err)
	}
	if _, err := secrets.Get(macos.ProxyPasswordKey(cp.ID)); !errors.Is(err, macos.ErrSecretNotFound) {
		t.Fatalf("expected acc2 custom proxy legacy password deleted from keychain, got %v", err)
	}
	gpCfgPreserved, err := db2.LoadProxyConfig(GlobalProxyID, secrets)
	if err != nil || gpCfgPreserved == nil || gpCfgPreserved.Password != "new-global-secret-pw" {
		t.Fatalf("expected shared global proxy password preserved, got %+v err=%v", gpCfgPreserved, err)
	}
	if gpAfter, err := db2.GetGlobalProxy(); err != nil || gpAfter == nil {
		t.Fatalf("expected shared global proxy record preserved, got %+v err=%v", gpAfter, err)
	}
}

type failingSecretStore struct {
	macos.SecretStore
	failSet    error
	failDelete error
}

func (f *failingSecretStore) Set(key, value string) error {
	if f.failSet != nil {
		return f.failSet
	}
	return f.SecretStore.Set(key, value)
}

func (f *failingSecretStore) Delete(key string) error {
	if f.failDelete != nil {
		return f.failDelete
	}
	return f.SecretStore.Delete(key)
}

func TestProxyKeychainErrorPreventsDBDivergence(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mem := macos.NewMemorySecretStore()
	// Seed legacy key to ensure URL change clears legacy key too.
	if _, _, err := db.SaveProxy(ProxyRecord{
		ID: GlobalProxyID, Scope: "global", Name: "初始代理", URL: "http://127.0.0.1:8080", Username: "u1",
	}, "pw1", true, mem); err != nil {
		t.Fatal(err)
	}
	_ = mem.Set(macos.ProxyPasswordKey(GlobalProxyID), "legacy-pw")

	// Failing Keychain Set must fail SaveProxy and leave old DB record intact.
	failSetStore := &failingSecretStore{SecretStore: mem, failSet: errors.New("keychain locked")}
	if _, _, err := db.SaveProxy(ProxyRecord{
		ID: GlobalProxyID, Scope: "global", Name: "新代理", URL: "http://127.0.0.1:9090", Username: "u2",
	}, "pw2", true, failSetStore); err == nil {
		t.Fatalf("expected SaveProxy to fail when Keychain Set fails")
	}
	gp, _ := db.GetGlobalProxy()
	if gp == nil || gp.URL != "http://127.0.0.1:8080" {
		t.Fatalf("expected old global proxy preserved after Keychain Set failure, got %+v", gp)
	}

	// Failing Keychain Delete must fail DeleteGlobalProxy and preserve DB record.
	failDelStore := &failingSecretStore{SecretStore: mem, failDelete: errors.New("keychain denied")}
	if err := db.DeleteGlobalProxy(failDelStore); err == nil {
		t.Fatalf("expected DeleteGlobalProxy to fail when Keychain Delete fails")
	}
	gp, _ = db.GetGlobalProxy()
	if gp == nil {
		t.Fatalf("expected global proxy row preserved when Keychain Delete fails")
	}

	// Changing URL with blank password when Keychain works must clear both endpoint and legacy keys.
	if _, changed, err := db.SaveProxy(ProxyRecord{
		ID: GlobalProxyID, Scope: "global", Name: "无密代理", URL: "http://127.0.0.1:9090",
	}, "", false, mem); err != nil || !changed {
		t.Fatalf("SaveProxy url change: changed=%v err=%v", changed, err)
	}
	cfg, err := db.LoadProxyConfig(GlobalProxyID, mem)
	if err != nil {
		t.Fatalf("LoadProxyConfig: %v", err)
	}
	if cfg.Password != "" {
		t.Fatalf("expected legacy and old endpoint passwords cleared on URL change, got %q", cfg.Password)
	}
}

func TestAccountNetworkModeSwitchAndPersistence(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}

	acc, _, err := db.AddAccount(AccountRecord{
		Provider:    "outlook",
		Email:       "msuser@outlook.com",
		Enabled:     true,
		NotifyBadge: true,
		NetworkMode: netx.ModeDirect,
	}, "", secrets)
	if err != nil {
		t.Fatal(err)
	}

	// Switching to ModeGlobal without a configured global proxy must return an error.
	if _, _, err := db.UpdateAccountNetwork(acc.ID, netx.ModeGlobal, nil, "", false, secrets); err == nil {
		t.Fatalf("expected UpdateAccountNetwork(ModeGlobal) to fail when global proxy is missing")
	}

	// Switch to custom proxy with password and remote image permission.
	updated, _, err := db.UpdateAccountNetwork(acc.ID, netx.ModeCustom, &ProxyRecord{
		Name:              "微软专属代理",
		URL:               "socks5://127.0.0.1:1080",
		Username:          "u1",
		AllowRemoteImages: true,
	}, "custom-pw-1", true, secrets)
	if err != nil {
		t.Fatalf("UpdateAccountNetwork custom: %v", err)
	}
	if updated.NetworkMode != netx.ModeCustom || updated.CustomProxyID == "" {
		t.Fatalf("expected ModeCustom with custom_proxy_id, got %+v", updated)
	}
	oldCustomID := updated.CustomProxyID

	// Edit custom proxy URL with blank password: resets AllowRemoteImages and clears old password.
	updated2, urlChanged, err := db.UpdateAccountNetwork(acc.ID, netx.ModeCustom, &ProxyRecord{
		Name:              "微软专属代理",
		URL:               "http://127.0.0.1:7890",
		Username:          "u1",
		AllowRemoteImages: true,
	}, "", false, secrets)
	if err != nil || !urlChanged {
		t.Fatalf("UpdateAccountNetwork url change: changed=%v err=%v", urlChanged, err)
	}
	if updated2.CustomProxyID != oldCustomID {
		t.Fatalf("expected same custom proxy ID reused on edit, got %s vs %s", updated2.CustomProxyID, oldCustomID)
	}
	cfg, err := db.LoadProxyConfig(oldCustomID, secrets)
	if err != nil || cfg == nil || cfg.Password != "" || cfg.AllowRemoteImages {
		t.Fatalf("expected password cleared and AllowRemoteImages reset on URL change, got %+v err=%v", cfg, err)
	}

	// Switch away from custom proxy back to ModeDirect: old custom proxy & secret must be cleaned up.
	updated3, _, err := db.UpdateAccountNetwork(acc.ID, netx.ModeDirect, nil, "", false, secrets)
	if err != nil {
		t.Fatalf("UpdateAccountNetwork direct: %v", err)
	}
	if updated3.NetworkMode != netx.ModeDirect || updated3.CustomProxyID != "" {
		t.Fatalf("expected ModeDirect with empty CustomProxyID, got %+v", updated3)
	}
	if gone, _ := db.GetProxy(oldCustomID); gone != nil {
		t.Fatalf("expected old exclusive custom proxy row deleted, got %+v", gone)
	}

	// 重启后仍应保持直连，且不再关联旧代理。
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()

	reloaded, err := db2.GetAccount(acc.ID)
	if err != nil || reloaded == nil {
		t.Fatalf("GetAccount after reopen: %+v err=%v", reloaded, err)
	}
	if reloaded.NetworkMode != netx.ModeDirect || reloaded.CustomProxyID != "" {
		t.Fatal("重启后账户网络模式或代理关联不正确")
	}
}

func TestOAuthMigrationPreservesLoginMethods(t *testing.T) {
	db, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.SQL().Exec(`
		ALTER TABLE accounts DROP COLUMN uses_oauth;
		PRAGMA user_version = 1;
		INSERT INTO accounts(id, provider, email, normalized_email, network_mode, created_at, updated_at)
		VALUES ('g', 'gmail', 'g@gmail.com', 'g@gmail.com', 'direct', 1, 1),
		       ('m', 'outlook', 'm@outlook.com', 'm@outlook.com', 'direct', 1, 1)
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.migrate(); err != nil {
		t.Fatal(err)
	}
	accounts, err := db.ListAccounts()
	if err != nil || len(accounts) != 2 {
		t.Fatalf("迁移后账户列表异常：%v", err)
	}
	for _, a := range accounts {
		if a.UsesOAuth != (a.Provider == "outlook") {
			t.Fatal("迁移改变了原账户的登录方式")
		}
	}
}

type googleTestKeychain struct {
	*macos.MemorySecretStore
	denied bool
}

func (k *googleTestKeychain) Get(name string) (string, error) {
	if k.denied {
		return "", errors.New("已拒绝钥匙串访问")
	}
	return k.MemorySecretStore.Get(name)
}

func (k googleTestKeychain) Add(name, value string) error { return k.Set(name, value) }

func TestGoogleCredentialsAfterRestartAndRemoval(t *testing.T) {
	dir := t.TempDir()
	keychain := &googleTestKeychain{MemorySecretStore: macos.NewMemorySecretStore()}
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	secrets := NewEncryptedSecretStore(db, keychain)
	const secret = "fake-refresh"
	for _, id := range []string{"first", "second", "password"} {
		rec := AccountRecord{ID: id, Provider: "gmail", Email: id + "@gmail.com", Enabled: true, UsesOAuth: id != "password", NetworkMode: netx.ModeDirect}
		if _, _, err := db.AddAccount(rec, secret, secrets); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets = NewEncryptedSecretStore(db, keychain)
	keychain.denied = true
	first := macos.AccountRefreshTokenKey("first")
	if err := db.UnlockCredentials(t.Context()); err == nil {
		t.Fatal("拒绝钥匙串访问后仍可继续浏览器授权")
	}
	keychain.denied = false
	if _, err := secrets.Get(first); err == nil {
		t.Fatal("后台读取不应自动重试已拒绝的钥匙串授权")
	}
	db.RetryCredentialUnlock()
	mgr := mail.NewOAuthTokenManager(netx.NewDialer(), secrets, mail.MicrosoftOAuthConfig{})
	tok := mail.OAuthTokenSet{AccessToken: "new-access", RefreshToken: "new-refresh"}
	if _, err := db.SQL().Exec(`UPDATE credentials SET ciphertext = X'00' WHERE name = ?`, first); err != nil {
		t.Fatal(err)
	}
	replace := func(rec AccountRecord) error {
		return mgr.ReplaceLogin(t.Context(), rec.ID, &tok, func(ctx context.Context) error {
			return db.ReplaceAccountLogin(ctx, rec, true, tok.RefreshToken, secrets)
		})
	}
	rec, err := db.GetAccount("first")
	if err != nil || rec == nil {
		t.Fatal("未找到账户")
	}
	if err := replace(*rec); err != nil {
		t.Fatalf("主动重新授权未能解锁并更新凭据：%v", err)
	}
	for _, id := range []string{"first", "second", "password"} {
		rec, err := db.GetAccount(id)
		if err != nil || rec == nil || rec.UsesOAuth != (id != "password") {
			t.Fatalf("重启后认证方式错误：%s", id)
		}
		key := macos.AccountRefreshTokenKey(id)
		if !rec.UsesOAuth {
			key = macos.AccountPasswordKey(id)
		}
		want := secret
		if key == first {
			want = tok.RefreshToken
		}
		if got, err := secrets.Get(key); err != nil || got != want {
			t.Fatalf("重启后凭据读取失败：%s", id)
		}
	}
	for _, id := range []string{"first", "second"} {
		rec, err := db.GetAccount(id)
		if err != nil || rec == nil {
			t.Fatal("未找到待删除账户")
		}
		if err := db.DeleteAccount(id, secrets); err != nil {
			t.Fatal(err)
		}
		if err := replace(*rec); err == nil {
			t.Fatal("迟到的重新授权不应写入已删除的账户")
		}
		if _, err := secrets.Get(macos.AccountRefreshTokenKey(id)); !errors.Is(err, macos.ErrSecretNotFound) {
			t.Fatal("移除账户后仍保留其刷新令牌")
		}
	}
}

func TestGmailLoginSwitchPreservesAccount(t *testing.T) {
	db, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := NewEncryptedSecretStore(db, &googleTestKeychain{MemorySecretStore: macos.NewMemorySecretStore()})
	proxy := &netx.ProxyConfig{Name: "邮箱代理", RawURL: "http://127.0.0.1:1080", Password: "proxy"}
	acc, _, err := db.AddAccountWithProxy(t.Context(), AccountRecord{
		Provider: "gmail", Email: "test@gmail.com", Enabled: true, NetworkMode: netx.ModeCustom,
		DisplayName: "工作", NotifyBadge: true,
	}, "old", proxy, secrets)
	if err != nil {
		t.Fatal(err)
	}
	id := MessageIdentity{AccountID: acc.ID, FolderName: "INBOX", UIDValidity: 1, UID: 2}
	if err := db.UpsertFolders(acc.ID, []FolderRecord{{Name: "INBOX", UIDValidity: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertMessageHeaders([]MessageRecord{{Identity: id, Unread: true}}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessageBody(id, "原邮件", "", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.QueuePendingFlagOp(id, true); err != nil {
		t.Fatal(err)
	}
	check := func(oauth bool, want string) AccountRecord {
		t.Helper()
		cur, err := db.GetAccount(acc.ID)
		if err != nil || cur == nil || cur.UsesOAuth != oauth || cur.DisplayName != acc.DisplayName || !cur.NotifyBadge || cur.CustomProxyID != acc.CustomProxyID {
			t.Fatal("切换后账户信息异常")
		}
		pol, err := db.EffectivePolicy(t.Context(), *cur, secrets)
		if err != nil || pol.Proxy == nil || pol.Proxy.Password != "proxy" || pol.Proxy.RawURL != proxy.RawURL {
			t.Fatal("专属代理未保留")
		}
		if got, err := secrets.Get(loginCredentialKey(acc.ID, oauth)); err != nil || got != want {
			t.Fatal("当前登录凭据错误")
		}
		if _, err := secrets.Get(loginCredentialKey(acc.ID, !oauth)); !errors.Is(err, macos.ErrSecretNotFound) {
			t.Fatal("仍有旧凭据残留")
		}
		if body, _, err := db.LoadMessageBody(id); err != nil || body == nil || body.BodyPlain != "原邮件" {
			t.Fatal("本地正文丢失")
		}
		if ops, err := db.ListPendingFlagOps(acc.ID); err != nil || len(ops) != 1 || !ops[0].TargetSeen {
			t.Fatal("待同步操作丢失")
		}
		return *cur
	}
	if _, err := db.SQL().Exec(`CREATE TEMP TRIGGER fail_delete BEFORE DELETE ON credentials
		BEGIN SELECT RAISE(ABORT, '模拟旧凭据删除失败'); END`); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceAccountLogin(t.Context(), acc, true, "refresh", secrets); err == nil {
		t.Fatal("未回滚失败的切换")
	}
	check(false, "old")
	if _, err := db.SQL().Exec(`DROP TRIGGER fail_delete`); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceAccountLogin(t.Context(), acc, true, "refresh", secrets); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceAccountLogin(t.Context(), acc, false, "stale", secrets); err == nil {
		t.Fatal("旧请求覆盖了新登录方式")
	}
	current := check(true, "refresh")
	if err := db.ReplaceAccountLogin(t.Context(), current, false, "new", secrets); err != nil {
		t.Fatal(err)
	}
	check(false, "new")
}

func TestAccountHelpersAndEffectivePolicyModes(t *testing.T) {
	db, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()

	acc, _, err := db.AddAccount(AccountRecord{
		Provider: "qq", Email: "Helper@QQ.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}

	// FindDuplicateAccount 大小写与空白不敏感
	dupID, dupFound, err := db.FindDuplicateAccount("QQ", "  helper@qq.com ")
	if err != nil || !dupFound || dupID != acc.ID {
		t.Fatalf("FindDuplicateAccount got id=%q found=%v err=%v", dupID, dupFound, err)
	}
	if noneID, noneFound, err := db.FindDuplicateAccount("163", "helper@qq.com"); err != nil || noneFound || noneID != "" {
		t.Fatalf("expected no duplicate for different provider, got id=%q found=%v err=%v", noneID, noneFound, err)
	}

	// SetAccountNotifyBadge
	if err := db.SetAccountNotifyBadge(acc.ID, false); err != nil {
		t.Fatal(err)
	}
	gotAcc, _ := db.GetAccount(acc.ID)
	if gotAcc.NotifyBadge {
		t.Fatal("expected NotifyBadge=false after SetAccountNotifyBadge")
	}

	// SetProxyRemoteImages
	gp, _, err := db.SaveProxy(ProxyRecord{
		ID: GlobalProxyID, Scope: "global", Name: "全局", URL: "http://127.0.0.1:7890", AllowRemoteImages: false,
	}, "gpw", true, secrets)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProxyRemoteImages(gp.ID, true); err != nil {
		t.Fatal(err)
	}
	gpAfter, _ := db.GetGlobalProxy()
	if !gpAfter.AllowRemoteImages {
		t.Fatal("expected AllowRemoteImages=true after SetProxyRemoteImages")
	}

	// EffectivePolicy 覆盖 direct / system / global / custom 与缺失代理报错
	ctx := context.Background()
	pDirect, err := db.EffectivePolicy(ctx, AccountRecord{NetworkMode: netx.ModeDirect}, secrets)
	if err != nil || pDirect.Mode != netx.ModeDirect || pDirect.Proxy != nil {
		t.Fatalf("unexpected direct policy: %+v err=%v", pDirect, err)
	}
	pSys, err := db.EffectivePolicy(ctx, AccountRecord{NetworkMode: netx.ModeSystem}, secrets)
	if err != nil || pSys.Mode != netx.ModeSystem {
		t.Fatalf("unexpected system policy: %+v err=%v", pSys, err)
	}
	pGlobal, err := db.EffectivePolicy(ctx, AccountRecord{NetworkMode: netx.ModeGlobal}, secrets)
	if err != nil || pGlobal.Mode != netx.ModeGlobal || pGlobal.Proxy == nil || pGlobal.Proxy.Password != "gpw" || !pGlobal.Proxy.AllowRemoteImages {
		t.Fatalf("unexpected global policy: %+v err=%v", pGlobal, err)
	}
	cp, _, err := db.SaveProxy(ProxyRecord{
		Scope: "custom", Name: "专属", URL: "socks5://127.0.0.1:1080", Username: "cu", AllowRemoteImages: true,
	}, "cpw", true, secrets)
	if err != nil {
		t.Fatal(err)
	}
	pCustom, err := db.EffectivePolicy(ctx, AccountRecord{NetworkMode: netx.ModeCustom, CustomProxyID: cp.ID}, secrets)
	if err != nil || pCustom.Mode != netx.ModeCustom || pCustom.Proxy == nil || pCustom.Proxy.Password != "cpw" || !pCustom.Proxy.AllowRemoteImages {
		t.Fatalf("unexpected valid custom policy: %+v err=%v", pCustom, err)
	}
	pMissingCustom, err := db.EffectivePolicy(ctx, AccountRecord{NetworkMode: netx.ModeCustom, CustomProxyID: "nonexistent"}, secrets)
	if err != nil || pMissingCustom.Mode != netx.ModeCustom || pMissingCustom.Proxy != nil {
		t.Fatalf("expected nil proxy for missing custom proxy, got %+v err=%v", pMissingCustom, err)
	}
	if _, err := db.EffectivePolicy(ctx, AccountRecord{NetworkMode: netx.NetworkMode("unknown")}, secrets); err == nil {
		t.Fatal("expected error for unknown network mode")
	}
}

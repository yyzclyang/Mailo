package sync

import (
	"context"
	"crypto/tls"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-sasl"
	"mailo/internal/mail"
	"mailo/internal/netx"
	"mailo/internal/platform/macos"
	"mailo/internal/store"
)

type gmailSession struct {
	imapserver.Session
	email, token string
}

func (s *gmailSession) AuthenticateMechanisms() []string { return []string{"XOAUTH2"} }

func (s *gmailSession) Authenticate(mech string) (sasl.Server, error) {
	if mech != "XOAUTH2" {
		return nil, imapserver.ErrAuthFailed
	}
	return s, nil
}

func (s *gmailSession) Next(response []byte) ([]byte, bool, error) {
	if response == nil {
		return nil, false, nil
	}
	if string(response) != "user="+s.email+"\x01auth=Bearer "+s.token+"\x01\x01" {
		return nil, false, imapserver.ErrAuthFailed
	}
	return nil, true, s.Session.Login(s.email, s.token)
}

func TestGmailAccountsOfflineRetryAndWake(t *testing.T) {
	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	engine := NewEngine(db, secrets, netx.NewDialer())
	opts := make(map[string]*mail.ConnectOptions)
	accounts := []string{"a@gmail.com", "b@gmail.com", "password@gmail.com"}
	var first store.AccountRecord
	var offline atomic.Bool
	offline.Store(true)
	for i, email := range accounts {
		oauth := i != 2
		token := "access-" + email
		var wrap func(imapserver.Session) imapserver.Session
		secret := token
		if oauth {
			secret = "refresh-" + email
			wrap = func(s imapserver.Session) imapserver.Session {
				return &gmailSession{s, email, token}
			}
		}
		addr, roots, user := startTestIMAPServer(t, email, token, wrap)
		appendSampleRFC822(t, user, "INBOX", 1, false)
		host, portStr, _ := net.SplitHostPort(addr)
		port, _ := strconv.Atoi(portStr)
		acc, _, err := db.AddAccount(store.AccountRecord{
			Provider: "gmail", Email: email, UsesOAuth: oauth, Enabled: true, NetworkMode: netx.ModeDirect,
		}, secret, secrets)
		if err != nil {
			t.Fatal(err)
		}
		opts[acc.ID] = &mail.ConnectOptions{HostOverride: host, PortOverride: port, TLSConfig: &tls.Config{RootCAs: roots, ServerName: host}}
		if i == 0 {
			first = acc
		}
		if oauth {
			if _, err := mail.TestOAuthLogin(t.Context(), engine.dialer, netx.Policy{Mode: netx.ModeDirect}, "gmail", email, token, opts[acc.ID]); err != nil {
				t.Fatal(err)
			}
		}
	}
	engine.ConnectOptionsFunc = func(a store.AccountRecord) *mail.ConnectOptions { return opts[a.ID] }
	engine.OAuthTokenFunc = func(ctx context.Context, a store.AccountRecord) (string, error) {
		if a.ID == first.ID && offline.Load() {
			return "", &netx.StageError{Stage: netx.StageProxy, Message: "模拟断网"}
		}
		v, err := secrets.GetContext(ctx, macos.AccountRefreshTokenKey(a.ID))
		if err != nil {
			if ctx.Err() == nil {
				t.Errorf("读取刷新令牌失败：%v", err)
			} else {
				t.Log("结束后台任务时取消了凭据读取")
			}
			return "", err
		}
		if v != "refresh-"+a.Email {
			t.Error("账户刷新令牌不匹配")
			return "", mail.ErrReauthRequired
		}
		return "access-" + a.Email, nil
	}
	events := make(chan SyncEvent, 32)
	s := NewScheduler(engine, db, func(ev SyncEvent) { events <- ev })
	s.BaseBackoff = 25 * time.Millisecond
	s.PollInterval = time.Hour
	defer s.Stop()
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	wait := func(recovering bool) {
		t.Helper()
		seen := map[string]bool{}
		timeout := time.After(5 * time.Second)
		for len(seen) < len(accounts) {
			select {
			case ev := <-events:
				if ev.Offline && recovering && ev.AccountID == first.ID && offline.Swap(false) {
					continue
				}
				if ev.Offline || !ev.UnreadKnown || ev.UnreadCount != 1 {
					t.Fatalf("同步异常：%+v", ev)
				}
				seen[ev.AccountID] = true
			case <-timeout:
				t.Fatalf("仅收到 %d 个账户的同步事件", len(seen))
			}
		}
	}
	wait(true)
	s.NotifyWakeOrNetworkRecovery()
	wait(false)
	if err := db.SetAccountEnabled(first.ID, false); err != nil {
		t.Fatal(err)
	}
	done := s.CancelAccount(first.ID)
	if done == nil || s.ActiveWorkerCount() != len(accounts)-1 {
		t.Fatal("暂停时未立即移除账户的后台任务")
	}
	if err := db.SetAccountEnabled(first.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("暂停前的任务未结束")
	}
	select {
	case ev := <-events:
		if ev.AccountID != first.ID || ev.Offline || ev.UnreadCount != 1 {
			t.Fatalf("快速恢复后同步异常：%+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("快速恢复后账户未重新同步")
	}
}

func TestGmailSessionUsesCurrentLogin(t *testing.T) {
	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const email = "switch@gmail.com"
	secrets := macos.NewMemorySecretStore()
	engine := NewEngine(db, secrets, netx.NewDialer())
	original, _, err := db.AddAccount(store.AccountRecord{
		Provider: "gmail", Email: email, Enabled: true, NetworkMode: netx.ModeDirect,
	}, "old", secrets)
	if err != nil {
		t.Fatal(err)
	}
	options := func(password string, wrap func(imapserver.Session) imapserver.Session) *mail.ConnectOptions {
		addr, roots, _ := startTestIMAPServer(t, email, password, wrap)
		host, port, _ := net.SplitHostPort(addr)
		n, _ := strconv.Atoi(port)
		return &mail.ConnectOptions{HostOverride: host, PortOverride: n, TLSConfig: &tls.Config{RootCAs: roots, ServerName: host}}
	}
	oauth := options("access", func(s imapserver.Session) imapserver.Session {
		return &gmailSession{s, email, "access"}
	})
	password := options("new", nil)
	engine.ConnectOptionsFunc = func(rec store.AccountRecord) *mail.ConnectOptions {
		if rec.UsesOAuth {
			return oauth
		}
		return password
	}
	mgr := mail.NewOAuthTokenManager(netx.NewDialer(), secrets, mail.MicrosoftOAuthConfig{})
	engine.OAuthTokenFunc = func(ctx context.Context, rec store.AccountRecord) (string, error) {
		return mgr.GmailAccessToken(ctx, rec.ID, netx.Policy{Mode: netx.ModeDirect})
	}
	change := func(old store.AccountRecord, tok *mail.OAuthTokenSet, secret string) {
		t.Helper()
		if err := mgr.ReplaceLogin(t.Context(), old.ID, tok, func(ctx context.Context) error {
			return db.ReplaceAccountLogin(ctx, old, tok != nil, secret, secrets)
		}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		// 模拟切换前排队的操作，连接必须使用数据库中最新的登录方式。
		sess, err := engine.OpenSession(ctx, old)
		if err != nil {
			t.Fatal(err)
		}
		sess.Close()
	}
	tok := &mail.OAuthTokenSet{AccessToken: "access", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour)}
	change(original, tok, tok.RefreshToken)
	current, err := db.GetAccount(original.ID)
	if err != nil || current == nil || !current.UsesOAuth {
		t.Fatal("切换后未保存授权方式")
	}
	change(*current, nil, "new")
}

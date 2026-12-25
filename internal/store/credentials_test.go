package store

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"mailo/internal/platform/macos"
)

type raceKeychain struct {
	getCalls int
	shared   string
}

func (k *raceKeychain) Get(account string) (string, error) {
	k.getCalls++
	if k.getCalls == 1 {
		return "", macos.ErrSecretNotFound
	}
	return k.shared, nil
}

func (k *raceKeychain) Add(account, secret string) error {
	return macos.ErrDuplicateSecret
}

func TestEncryptedSecretStoreCRUDAndDuplicateKeyRace(t *testing.T) {
	// 1. 首次并发初始化命中 ErrDuplicateSecret 时回退 Get 使用已有主密钥
	rawKey := make([]byte, 32)
	_, _ = rand.Read(rawKey)
	sharedKey := base64.StdEncoding.EncodeToString(rawKey)

	db, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	rk := &raceKeychain{shared: sharedKey}
	secrets := NewEncryptedSecretStore(db, rk)

	if err := secrets.Set("k1", "secret-v1"); err != nil {
		t.Fatalf("Set with ErrDuplicateSecret race failed: %v", err)
	}
	if got, err := secrets.Get("k1"); err != nil || got != "secret-v1" {
		t.Fatalf("Get after race unlock got %q err=%v", got, err)
	}

	// 2. UpdateExisting：不存在返回 ErrSecretNotFound、ctx 取消报错、存在时复用已解锁会话更新密文
	if err := secrets.UpdateExisting(context.Background(), "missing", "v"); !errors.Is(err, macos.ErrSecretNotFound) {
		t.Fatalf("expected ErrSecretNotFound, got %v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := secrets.UpdateExisting(canceled, "k1", "v2"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if err := secrets.UpdateExisting(context.Background(), "k1", "secret-v2"); err != nil {
		t.Fatalf("UpdateExisting failed: %v", err)
	}
	if got, err := secrets.Get("k1"); err != nil || got != "secret-v2" {
		t.Fatalf("Get after UpdateExisting got %q err=%v", got, err)
	}

	// 3. Delete 删空凭据表后必须重置 session，未解锁状态下 UpdateExisting 必须返回 errCredentialsReset
	if err := secrets.Delete("k1"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	db.credentials.mu.Lock()
	sessionAfterEmpty := db.credentials.session
	db.credentials.mu.Unlock()
	if sessionAfterEmpty != nil {
		t.Fatal("expected credentials session reset to nil after deleting last credential")
	}
	if _, err := secrets.Get("k1"); !errors.Is(err, macos.ErrSecretNotFound) {
		t.Fatalf("expected ErrSecretNotFound after Delete, got %v", err)
	}
	// 注入占位密文以验证在 session==nil 时 UpdateExisting 不会静默触发解锁，而是返回 errCredentialsReset
	if _, err := db.SQL().Exec(`INSERT INTO credentials(name, ciphertext) VALUES ('k2', X'01')`); err != nil {
		t.Fatal(err)
	}
	if err := secrets.UpdateExisting(context.Background(), "k2", "v3"); !errors.Is(err, errCredentialsReset) {
		t.Fatalf("expected errCredentialsReset when session is nil, got %v", err)
	}
}

func TestEncryptedSecretStoreKeyErrors(t *testing.T) {
	dir := t.TempDir()
	kc := &googleTestKeychain{MemorySecretStore: macos.NewMemorySecretStore()}
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	secrets := NewEncryptedSecretStore(db, kc)
	if err := secrets.Set("item", "top-secret"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// 1. 有密文但主密钥丢失 -> 拒绝重建密钥并明确报错
	db2, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	emptyKC := &googleTestKeychain{MemorySecretStore: macos.NewMemorySecretStore()}
	s2 := NewEncryptedSecretStore(db2, emptyKC)
	if _, err := s2.Get("item"); err == nil || !strings.Contains(err.Error(), "主密钥已丢失") {
		t.Fatalf("expected missing master key error, got %v", err)
	}
	_ = db2.Close()

	// 2. 主密钥格式无效 -> 明确报错
	db3, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	badFmtKC := &googleTestKeychain{MemorySecretStore: macos.NewMemorySecretStore()}
	_ = badFmtKC.Set(masterKeyAccount, "not-valid-32-byte-key")
	s3 := NewEncryptedSecretStore(db3, badFmtKC)
	if _, err := s3.Get("item"); err == nil || !strings.Contains(err.Error(), "格式无效") {
		t.Fatalf("expected invalid format error, got %v", err)
	}
	_ = db3.Close()

	// 3. 主密钥与本地数据库摘要不匹配 -> 明确报错
	db4, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	otherKey := make([]byte, 32)
	_, _ = rand.Read(otherKey)
	wrongKC := &googleTestKeychain{MemorySecretStore: macos.NewMemorySecretStore()}
	_ = wrongKC.Set(masterKeyAccount, base64.StdEncoding.EncodeToString(otherKey))
	s4 := NewEncryptedSecretStore(db4, wrongKC)
	if _, err := s4.Get("item"); err == nil || !strings.Contains(err.Error(), "不匹配") {
		t.Fatalf("expected digest mismatch error, got %v", err)
	}
	_ = db4.Close()

	// 4. 密文被篡改 -> 报凭据损坏
	db5, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db5.Close()
	if _, err := db5.SQL().Exec(`UPDATE credentials SET ciphertext = X'010203' WHERE name = 'item'`); err != nil {
		t.Fatal(err)
	}
	s5 := NewEncryptedSecretStore(db5, kc)
	if _, err := s5.Get("item"); err == nil || !strings.Contains(err.Error(), "损坏") {
		t.Fatalf("expected corrupted ciphertext error, got %v", err)
	}
}

package store

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"sync"

	"mailo/internal/platform/macos"
)

const masterKeyAccount = "mailo:master-key:v1"

var errCredentialsReset = errors.New("凭据已重置，请重试")

type credentialKeychain interface {
	Get(account string) (string, error)
	Add(account, secret string) error
}

type encryptedSecretStore struct {
	db       *DB
	keychain credentialKeychain
	mu       sync.Mutex
	session  *credentialSession
}

type credentialSession struct {
	ready chan struct{}
	aead  cipher.AEAD
	err   error
}

// 启动时将凭据存储绑定到数据库，事务始终使用同一连接写入密文。
func NewEncryptedSecretStore(db *DB, keychain credentialKeychain) macos.SecretStore {
	db.credentials = &encryptedSecretStore{db: db, keychain: keychain}
	return db.credentials
}

// 正在进行的授权由所有请求共享，手动重试只清除已完成的失败结果。
func (d *DB) RetryCredentialUnlock() {
	if d == nil || d.credentials == nil {
		return
	}
	s := d.credentials
	s.mu.Lock()
	if s.session != nil && s.session.err != nil {
		s.session = nil
	}
	s.mu.Unlock()
}

// 重新授权前先确认能保存凭据，避免在浏览器授权成功后才发现钥匙串不可用。
func (d *DB) UnlockCredentials(ctx context.Context) error {
	if d.credentials == nil {
		return nil
	}
	_, err := d.credentials.currentSession(ctx)
	return err
}

// 系统授权由各账户共享，取消任一任务只结束该任务的等待。
func (s *encryptedSecretStore) currentSession(ctx context.Context) (*credentialSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	session := s.session
	if session == nil {
		session = &credentialSession{ready: make(chan struct{})}
		s.session = session
		go s.unlockSession(session)
	}
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-session.ready:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return session, session.err
	}
}

func (s *encryptedSecretStore) unlockSession(session *credentialSession) {
	aead, err := s.unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session != session {
		aead, err = nil, errCredentialsReset
	}
	session.aead, session.err = aead, err
	close(session.ready)
}

// 只在没有任何密文时允许建立新的密钥绑定。
func (s *encryptedSecretStore) unlock() (cipher.AEAD, error) {
	var digest []byte
	var hasData bool
	err := s.db.sql.QueryRow(`SELECT EXISTS(SELECT 1 FROM credentials),
		(SELECT digest FROM credential_key WHERE id = 1)`).Scan(&hasData, &digest)
	if err != nil {
		return nil, err
	}
	encoded, err := s.keychain.Get(masterKeyAccount)
	if errors.Is(err, macos.ErrSecretNotFound) {
		if hasData {
			return nil, errors.New("主密钥已丢失，无法解密本地凭据")
		}
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		encoded = base64.StdEncoding.EncodeToString(key)
		clear(key)
		if addErr := s.keychain.Add(masterKeyAccount, encoded); addErr != nil {
			// 多配置目录并发首次初始化时，若另一实例已创建主密钥则回退读取继续解锁。
			if errors.Is(addErr, macos.ErrDuplicateSecret) {
				encoded, err = s.keychain.Get(masterKeyAccount)
				if err != nil {
					return nil, err
				}
			} else {
				return nil, addErr
			}
		}
	} else if err != nil {
		return nil, err
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(key) != 32 {
		clear(key)
		return nil, errors.New("钥匙串中的主密钥格式无效")
	}
	defer clear(key)
	sum := sha256.Sum256(key)
	if !bytes.Equal(digest, sum[:]) {
		if hasData {
			return nil, errors.New("主密钥与本地数据库不匹配")
		}
		// 钥匙串授权可能耗时较长，写入 digest 前在事务内再次确认凭据表仍为空。
		tx, txErr := s.db.sql.Begin()
		if txErr != nil {
			return nil, txErr
		}
		var stillHasData bool
		var curDigest []byte
		if qErr := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM credentials), (SELECT digest FROM credential_key WHERE id = 1)`).Scan(&stillHasData, &curDigest); qErr != nil {
			_ = tx.Rollback()
			return nil, qErr
		}
		if stillHasData && !bytes.Equal(curDigest, sum[:]) {
			_ = tx.Rollback()
			return nil, errors.New("主密钥与本地数据库不匹配")
		}
		if !bytes.Equal(curDigest, sum[:]) {
			if _, eErr := tx.Exec(`INSERT INTO credential_key(id, digest) VALUES (1, ?)
				ON CONFLICT(id) DO UPDATE SET digest = excluded.digest`, sum[:]); eErr != nil {
				_ = tx.Rollback()
				return nil, eErr
			}
		}
		if cErr := tx.Commit(); cErr != nil {
			return nil, cErr
		}
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func readCiphertext(ctx context.Context, q accountReader, name string) ([]byte, error) {
	var data []byte
	err := q.QueryRowContext(ctx, `SELECT ciphertext FROM credentials WHERE name = ?`, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, macos.ErrSecretNotFound
	}
	return data, err
}

func (s *encryptedSecretStore) Get(name string) (string, error) {
	return s.GetContext(context.Background(), name)
}

func (s *encryptedSecretStore) GetContext(ctx context.Context, name string) (string, error) {
	data, err := readCiphertext(ctx, s.db.sql, name)
	if err != nil {
		return "", err
	}
	return s.decrypt(ctx, name, data)
}

func (s *encryptedSecretStore) decrypt(ctx context.Context, name string, data []byte) (string, error) {
	session, err := s.currentSession(ctx)
	if err != nil {
		return "", err
	}
	value, err := session.aead.Open(nil, nil, data, []byte(name))
	if err != nil {
		return "", errors.New("本地凭据损坏，请重新添加账户或重新填写代理密码")
	}
	return string(value), nil
}

type accountTx struct {
	*sql.Tx
	vault   *encryptedSecretStore
	secrets macos.SecretStore
	removed bool
}

func (d *DB) accountTransaction(secrets macos.SecretStore, fn func(*accountTx) error) error {
	return d.accountTransactionContext(context.Background(), secrets, fn)
}

func (d *DB) accountTransactionContext(ctx context.Context, secrets macos.SecretStore, fn func(*accountTx) error) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := &accountTx{Tx: tx, vault: d.credentials, secrets: secrets}
	if err := fn(t); err != nil {
		return err
	}
	if !t.removed {
		return tx.Commit()
	}
	var empty bool
	if err := tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM credentials)`).Scan(&empty); err != nil {
		return err
	}
	if !empty {
		return tx.Commit()
	}

	// 保持锁覆盖空表删凭据提交，确保并发 prepareCredential 绝不会把已作废会话的密文写入空库。
	t.vault.mu.Lock()
	defer t.vault.mu.Unlock()
	if err := tx.Commit(); err != nil {
		return err
	}
	t.vault.session = nil
	return nil
}

func (t *accountTx) deleteCredential(name string) error {
	if t.vault == nil {
		if t.secrets == nil {
			return nil
		}
		err := t.secrets.Delete(name)
		if errors.Is(err, macos.ErrSecretNotFound) {
			return nil
		}
		return err
	}
	res, err := t.Exec(`DELETE FROM credentials WHERE name = ?`, name)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	t.removed = t.removed || n > 0
	return err
}

type credentialWrite func(*accountTx) error

// 授权与加密在事务外完成。若等待写入时最后一条凭据已被删除，整笔事务回滚。
func (d *DB) prepareCredential(ctx context.Context, name, value string) (credentialWrite, error) {
	s := d.credentials
	if s == nil {
		return func(t *accountTx) error { return t.secrets.Set(name, value) }, nil
	}
	session, err := s.currentSession(ctx)
	if err != nil {
		return nil, err
	}
	data := session.aead.Seal(nil, nil, []byte(value), []byte(name))
	return func(t *accountTx) error {
		s.mu.Lock()
		current := s.session == session
		s.mu.Unlock()
		if !current {
			return errCredentialsReset
		}
		_, err := t.Exec(`INSERT INTO credentials(name, ciphertext) VALUES (?, ?)
			ON CONFLICT(name) DO UPDATE SET ciphertext = excluded.ciphertext`, name, data)
		return err
	}, nil
}

func (s *encryptedSecretStore) Set(name, value string) error {
	write, err := s.db.prepareCredential(context.Background(), name, value)
	if err != nil {
		return err
	}
	return s.db.accountTransaction(s, write)
}

// 令牌轮换只复用读取原令牌时已解锁的密钥，不允许迟到的响应发起授权。
func (s *encryptedSecretStore) UpdateExisting(ctx context.Context, name, value string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tx, err := s.db.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM credentials WHERE name = ?)`, name).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return macos.ErrSecretNotFound
	}
	s.mu.Lock()
	session := s.session
	if session == nil || session.aead == nil {
		s.mu.Unlock()
		return errCredentialsReset
	}
	s.mu.Unlock()
	data := session.aead.Seal(nil, nil, []byte(value), []byte(name))
	res, err := tx.ExecContext(ctx, `UPDATE credentials SET ciphertext = ? WHERE name = ?`, data, name)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return macos.ErrSecretNotFound
	}
	return tx.Commit()
}

func (s *encryptedSecretStore) Delete(name string) error {
	return s.db.accountTransaction(s, func(tx *accountTx) error {
		return tx.deleteCredential(name)
	})
}

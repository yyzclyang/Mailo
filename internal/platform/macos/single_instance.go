package macos

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	activateCmd        = "ACTIVATE\n"
	maxSocketLineBytes = 64
	maxUnixSunPath     = 96 // 保守低于 macOS sun_path 104 字节上限
)

// ErrAlreadyRunning is returned when another live Mailo instance already owns the lock
// and has been signaled to activate its window.
var ErrAlreadyRunning = errors.New("another Mailo instance is already running")

// SingleInstance ensures only one Mailo process runs per config directory.
// It uses an OS-managed flock (automatically released on crash/SIGKILL) paired with
// a Unix domain socket for activating the existing window.
type SingleInstance struct {
	lockFile *os.File
	sockPath string
	listener net.Listener

	mu         sync.Mutex
	onActivate func()
	closed     bool
}

// AcquireSingleInstance tries to become the primary instance for dir.
// If another live instance holds the lock, it sends an activate signal to that instance
// and returns ErrAlreadyRunning.
func AcquireSingleInstance(dir string, onActivate func()) (*SingleInstance, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create config dir: %w", err)
	}

	lockPath := filepath.Join(dir, "mailo.lock")
	sockPath := socketPathForDir(dir)

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}

	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			if sigErr := signalExistingInstance(sockPath); sigErr != nil {
				return nil, fmt.Errorf("%w (activate failed: %v)", ErrAlreadyRunning, sigErr)
			}
			return nil, ErrAlreadyRunning
		}
		return nil, fmt.Errorf("flock: %w", err)
	}

	// We hold the exclusive lock. Any leftover socket is from a previous abnormal exit.
	if err := ensureSocketParentDir(sockPath); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, fmt.Errorf("prepare activation socket dir: %w", err)
	}
	_ = os.Remove(sockPath)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, fmt.Errorf("listen activation socket: %w", err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, fmt.Errorf("chmod activation socket: %w", err)
	}

	si := &SingleInstance{
		lockFile:   f,
		sockPath:   sockPath,
		listener:   ln,
		onActivate: onActivate,
	}
	go si.serve()
	return si, nil
}

// SetOnActivate updates the callback invoked when a secondary instance wakes this one.
func (s *SingleInstance) SetOnActivate(fn func()) {
	s.mu.Lock()
	s.onActivate = fn
	s.mu.Unlock()
}

func (s *SingleInstance) serve() {
	sem := make(chan struct{}, 4)
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		select {
		case sem <- struct{}{}:
			go func(c net.Conn) {
				defer func() { <-sem }()
				s.handleConn(c)
			}(conn)
		default:
			_ = conn.Close()
		}
	}
}

func (s *SingleInstance) handleConn(conn net.Conn) {
	defer conn.Close()
	if !verifyPeerUID(conn) {
		return
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(io.LimitReader(conn, maxSocketLineBytes)).ReadString('\n')
	if err != nil {
		return
	}
	if strings.TrimSpace(line) == "ACTIVATE" {
		s.mu.Lock()
		fn := s.onActivate
		s.mu.Unlock()
		if fn != nil {
			fn()
		}
		_, _ = conn.Write([]byte("OK\n"))
	}
}

func verifyPeerUID(conn net.Conn) bool {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return false
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return false
	}
	var allowed bool
	_ = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		if err == nil && cred != nil && cred.Uid == uint32(os.Getuid()) {
			allowed = true
		}
	})
	return allowed
}

// Close releases the socket and exclusive lock cleanly.
func (s *SingleInstance) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	var errs []error
	if s.listener != nil {
		if err := s.listener.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.sockPath != "" {
		if err := os.Remove(s.sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if s.lockFile != nil {
		_ = syscall.Flock(int(s.lockFile.Fd()), syscall.LOCK_UN)
		if err := s.lockFile.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func socketPathForDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	// 解析 macOS 符号链接（如 /var -> /private/var），确保软链与真实路径算出的 socket 路径一致。
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	// 1. 优先放在已为 0700 权限的配置目录内，避免共享目录预占 DoS。
	direct := filepath.Join(abs, "mailo.sock")
	if len(direct) <= maxUnixSunPath {
		return direct
	}
	sum := sha256.Sum256([]byte(abs))
	sockName := "s-" + hex.EncodeToString(sum[:8]) + ".sock"
	uidFolder := fmt.Sprintf("mailo-%d", os.Getuid())
	// 2. 次选当前用户的 os.TempDir() 下属主专属子目录，前提是总长度不超过 macOS sun_path 上限。
	tmpCandidate := filepath.Join(os.TempDir(), uidFolder, sockName)
	if len(tmpCandidate) <= maxUnixSunPath {
		return tmpCandidate
	}
	// 3. 兜底 /tmp 下属主专属子目录（长度恒约 39 字节，避免长 $TMPDIR 触发 bind: invalid argument）。
	return filepath.Join("/tmp", uidFolder, sockName)
}

func ensureSocketParentDir(sockPath string) error {
	parent := filepath.Dir(sockPath)
	// 先创建再无条件 Lstat 校验非软链与属主，消除 ENOENT 到 MkdirAll 之间的创建期 TOCTOU。
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(parent)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("unsafe socket parent dir %q", parent)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("socket parent dir %q owned by uid %d", parent, st.Uid)
	}
	return os.Chmod(parent, 0o700)
}

func signalExistingInstance(sockPath string) error {
	var lastErr error
	for range 5 {
		conn, err := net.DialTimeout("unix", sockPath, 500*time.Millisecond)
		if err != nil {
			lastErr = err
			time.Sleep(80 * time.Millisecond)
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, err = conn.Write([]byte(activateCmd))
		if err != nil {
			_ = conn.Close()
			lastErr = err
			continue
		}
		resp, err := bufio.NewReader(io.LimitReader(conn, maxSocketLineBytes)).ReadString('\n')
		_ = conn.Close()
		if err == nil && strings.TrimSpace(resp) == "OK" {
			return nil
		}
		lastErr = err
	}
	if lastErr == nil {
		return errors.New("no response from existing instance")
	}
	return lastErr
}

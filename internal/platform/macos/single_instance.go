package macos

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const activateCmd = "ACTIVATE\n"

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
	_ = os.Remove(sockPath)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, fmt.Errorf("listen activation socket: %w", err)
	}
	_ = os.Chmod(sockPath, 0o600)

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
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return
			}
			continue
		}
		go s.handleConn(conn)
	}
}

func (s *SingleInstance) handleConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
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
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(os.TempDir(), "mailo-"+hex.EncodeToString(sum[:8])+".sock")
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
		resp, err := bufio.NewReader(conn).ReadString('\n')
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

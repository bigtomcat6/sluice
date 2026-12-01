package supervisor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"sluice/internal/platform"
)

const managerLogLimit int64 = 5 * 1024 * 1024

// managerLog records stable codes only. It never receives IPC frames, paths,
// credentials or arbitrary error text.
type managerLog struct {
	mu   sync.Mutex
	path string
	file *os.File
}

func newManagerLog(path string) *managerLog {
	l := &managerLog{path: path}
	if path == "" {
		return l
	}
	if err := l.open(); err != nil {
		l.file = nil
	}
	return l
}

func (l *managerLog) open() error {
	if err := platform.EnsurePrivateDir(filepath.Dir(l.path)); err != nil {
		return err
	}
	if info, err := os.Lstat(l.path); err == nil {
		if !info.Mode().IsRegular() {
			return os.ErrPermission
		}
		if err := platform.VerifyPrivateFile(l.path); err != nil {
			return err
		}
		if info.Size() >= managerLogLimit {
			if err := l.rotate(); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if _, err := os.Lstat(l.path); os.IsNotExist(err) {
		if err := platform.WritePrivateFile(l.path, nil); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	l.file = f
	return nil
}

func (l *managerLog) rotate() error {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	names := []string{"", ".1", ".2", ".3"}
	for i := len(names) - 1; i >= 1; i-- {
		from := l.path
		if i > 1 {
			from += names[i-1]
		}
		if err := os.Rename(from, l.path+names[i]); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (l *managerLog) code(code string) {
	if l == nil || l.path == "" {
		return
	}
	if !codeToken(code) {
		return
	}
	raw, err := json.Marshal(struct {
		TS   int64  `json:"ts"`
		Code string `json:"code"`
	}{TS: time.Now().UTC().UnixMilli(), Code: code})
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		if err := l.open(); err != nil {
			return
		}
	}
	if info, err := l.file.Stat(); err == nil && info.Size()+int64(len(raw)) > managerLogLimit {
		if err := l.rotate(); err == nil {
			_ = l.open()
		}
	}
	if l.file != nil {
		_, _ = l.file.Write(raw)
	}
}

func (l *managerLog) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

func codeToken(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

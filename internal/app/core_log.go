package app

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"sluice/internal/control"
	"sluice/internal/platform"
)

const coreLogLimit = 5 * 1024 * 1024

type coreLog struct {
	mu     sync.Mutex
	stderr io.Writer
	path   string
	file   *os.File
	warned bool
}

func newCoreLog(state string, stderr io.Writer) *coreLog {
	l := &coreLog{stderr: stderr, path: filepath.Join(state, "logs", "core.log")}
	if platform.EnsurePrivateDir(filepath.Dir(l.path)) != nil || l.open() != nil {
		l.warn()
	}
	return l
}
func (l *coreLog) warn() {
	if !l.warned {
		l.warned = true
		_, _ = io.WriteString(l.stderr, "sluice: core log unavailable\n")
	}
}
func (l *coreLog) open() error {
	if st, err := os.Lstat(l.path); err == nil {
		if !st.Mode().IsRegular() {
			return os.ErrPermission
		}
		if err := platform.VerifyPrivateFile(l.path); err != nil {
			return err
		}
		if st.Size() >= coreLogLimit {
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
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	l.file = f
	return nil
}
func (l *coreLog) rotate() error {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	for i := 3; i >= 1; i-- {
		from := l.path
		if i > 1 {
			from += []string{"", "", ".1", ".2"}[i]
		}
		to := l.path + []string{"", ".1", ".2", ".3"}[i]
		if err := os.Rename(from, to); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
func (l *coreLog) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.stderr.Write(b)
	if l.file != nil {
		st, e := l.file.Stat()
		size := int64(0)
		if e == nil {
			size = st.Size()
		}
		for len(b) > 0 && e == nil {
			if size >= coreLogLimit {
				e = l.rotate()
				if e == nil {
					e = l.open()
				}
				size = 0
			}
			if e != nil {
				break
			}
			count := min(len(b), coreLogLimit-int(size))
			var written int
			written, e = l.file.Write(b[:count])
			if e == nil && written != count {
				e = io.ErrShortWrite
			}
			size += int64(written)
			b = b[written:]
		}
		if e != nil {
			l.warn()
			if l.file != nil {
				l.file.Close()
				l.file = nil
			}
		}
	}
	return n, err
}
func (l *coreLog) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}
func tailCoreLog(state string, n int) control.LogResult {
	result := control.LogResult{Lines: []string{}}
	raw, err := platform.ReadPrivateFile(filepath.Join(state, "logs", "core.log"), coreLogLimit+4096)
	if err != nil {
		return result
	}
	result.Available = true
	text := strings.TrimSuffix(string(raw), "\n")
	if len(raw) == 0 || n == 0 {
		return result
	}
	lines := strings.Split(text, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for _, line := range lines {
		if len(line) > 4096 {
			line = line[:4096]
		}
		result.Lines = append(result.Lines, line)
	}
	return result
}

//go:build sluice_f2b_rust_response

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"sluice/internal/app"
)

const (
	f2bEvidenceEnv    = "SLUICE_F2B_RESPONSE_EVIDENCE"
	f2bEvidenceHeader = "X-Sluice-F2B-Evidence"
)

type f2bEvidenceRecord struct {
	Version   int    `json:"version"`
	Nonce     string `json:"nonce"`
	Operation string `json:"operation"`
	Upstream  string `json:"upstream"`
	Client    string `json:"client"`
	Stream    bool   `json:"stream"`
}

type f2bEvidenceChannel struct {
	mu   sync.Mutex
	file *os.File
	err  error
}

func f2bPrepareEvidence(ctx context.Context, args []string, root *os.Root) (context.Context, func() error, error) {
	path := strings.TrimSpace(os.Getenv(f2bEvidenceEnv))
	if path == "" {
		return ctx, func() error { return nil }, nil
	}
	// Accept only the harness's exact invocation, not a second CLI parser.
	// Core consumes those same args and loads the original config itself.
	if len(args) != 5 || args[0] != "--config" || args[2] != "--state-dir" || args[4] != "serve" {
		return nil, nil, errors.New("F2b evidence requires --config PATH --state-dir PATH serve")
	}
	if canonical, err := filepath.EvalSymlinks(root.Name()); err != nil || canonical != root.Name() || !filepath.IsAbs(canonical) {
		return nil, nil, errors.New("F2b evidence requires a canonical STRICT_LOOP_CONTAINER")
	}
	info, err := root.Stat(".")
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		return nil, nil, errors.New("STRICT_LOOP_CONTAINER must be a private directory")
	}
	home, err := os.UserHomeDir()
	if err != nil || home != root.Name() || os.Getenv("ROUTER_TEST_INSTANCE") != "1" {
		return nil, nil, errors.New("F2b evidence requires an isolated test instance with its home at STRICT_LOOP_CONTAINER")
	}
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "APPDATA", "LOCALAPPDATA", "ROUTER_TEST_RUNTIME_ROOT"} {
		if value := os.Getenv(name); value != "" {
			if info, err := f2bFixturePath(root, value); err != nil || !info.IsDir() {
				return nil, nil, fmt.Errorf("F2b evidence requires %s inside STRICT_LOOP_CONTAINER", name)
			}
		}
	}
	if info, err := f2bFixturePath(root, args[1]); err != nil || !info.Mode().IsRegular() {
		return nil, nil, errors.New("F2b evidence requires a regular config inside STRICT_LOOP_CONTAINER")
	}
	if info, err := f2bFixturePath(root, args[3]); err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, nil, errors.New("F2b evidence requires a private state directory inside STRICT_LOOP_CONTAINER")
	}
	channel, err := f2bOpenEvidence(root, path)
	if err != nil {
		return nil, nil, err
	}
	return app.WithF2bResponseEvidence(ctx, channel.bind), channel.close, nil
}

func f2bRelativePath(root *os.Root, path string) (string, error) {
	rel, err := filepath.Rel(root.Name(), path)
	if err != nil || path != filepath.Clean(path) || !filepath.IsAbs(path) || !filepath.IsLocal(rel) || rel == "." {
		return "", errors.New("must name a path inside STRICT_LOOP_CONTAINER")
	}
	return rel, nil
}

// The Core takes the original paths, so reject symlink components rather than
// silently resolving them to a different fixture. The harness owns this root.
func f2bFixturePath(root *os.Root, path string) (os.FileInfo, error) {
	rel, err := f2bRelativePath(root, path)
	if err != nil {
		return nil, err
	}
	var info os.FileInfo
	var prefix string
	for _, component := range strings.Split(rel, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, component)
		info, err = root.Lstat(prefix)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("fixture path contains a symlink")
		}
	}
	return info, nil
}

func f2bOpenEvidence(root *os.Root, path string) (*f2bEvidenceChannel, error) {
	rel, err := f2bRelativePath(root, path)
	if err != nil || filepath.Ext(rel) != ".jsonl" {
		return nil, fmt.Errorf("%s must name a .jsonl file inside STRICT_LOOP_CONTAINER", f2bEvidenceEnv)
	}
	parent, err := root.OpenRoot(filepath.Dir(rel))
	if err != nil {
		return nil, fmt.Errorf("open evidence parent: %w", err)
	}
	defer parent.Close()
	info, err := parent.Stat(".")
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("evidence parent must be a private directory")
	}
	name := filepath.Base(rel)
	file, err := parent.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create F2b evidence: %w", err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		_ = parent.Remove(name)
		return nil, fmt.Errorf("secure F2b evidence: %w", err)
	}
	return &f2bEvidenceChannel{file: file}, nil
}

func (c *f2bEvidenceChannel) bind(r *http.Request) func(operation, source, target string) {
	values := r.Header.Values(f2bEvidenceHeader)
	if len(values) != 1 || !f2bValidEvidenceNonce(values[0]) {
		return nil
	}
	nonce := values[0]
	return func(operation, source, target string) {
		c.observe(f2bEvidenceRecord{Version: 1, Nonce: nonce, Operation: operation, Upstream: source, Client: target, Stream: strings.HasPrefix(operation, "stream-")})
	}
}

func f2bValidEvidenceNonce(nonce string) bool {
	if len(nonce) == 0 || len(nonce) > 256 {
		return false
	}
	for i := 0; i < len(nonce); i++ {
		if nonce[i] < 0x21 || nonce[i] > 0x7e || nonce[i] == ',' {
			return false
		}
	}
	return true
}

func (c *f2bEvidenceChannel) observe(record f2bEvidenceRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.file != nil && c.err == nil {
		if err := json.NewEncoder(c.file).Encode(record); err != nil {
			c.err = fmt.Errorf("write F2b evidence: %w", err)
		}
	}
}

func (c *f2bEvidenceChannel) close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.file != nil {
		if err := c.file.Close(); err != nil && c.err == nil {
			c.err = fmt.Errorf("close F2b evidence: %w", err)
		}
		c.file = nil
	}
	return c.err
}

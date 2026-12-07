// Package cache provides a content-addressed, crash-safe disk cache for
// effectgo export data, per-package analysis actions, and whole-run manifests.
//
// All cache operations degrade gracefully: an unwritable cache directory or a
// corrupt entry behaves as a cache miss and never causes an analysis error.
package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const (
	// EnvDisable disables all cache reads and writes when set to "off", "0", or "false".
	EnvDisable = "EFFECTGO_CACHE"
	// EnvDir overrides the default cache directory (os.UserCacheDir()/effectgo).
	EnvDir = "EFFECTGO_CACHE_DIR"

	// SchemaVersion is mixed into all cache keys; bump on any format change.
	SchemaVersion = "effectgo-cache-v1"
)

// Store is a content-addressed on-disk store. A nil or disabled Store treats
// every lookup as a miss and every write as a no-op.
type Store struct {
	dir     string
	enabled bool
}

// Disabled reports whether the environment disables caching.
func Disabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvDisable))) {
	case "off", "0", "false":
		return true
	}
	return false
}

// Open opens the default cache store unless disabled is true or EFFECTGO_CACHE
// disables caching. If the cache directory cannot be determined or created, a
// disabled Store is returned.
func Open(disabled bool) *Store {
	if disabled || Disabled() {
		return &Store{}
	}
	dir := strings.TrimSpace(os.Getenv(EnvDir))
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil || base == "" {
			return &Store{}
		}
		dir = filepath.Join(base, "effectgo")
	}
	return OpenDir(dir)
}

// OpenDir opens a cache store rooted at dir. If dir is empty or cannot be
// created, a disabled Store is returned.
func OpenDir(dir string) *Store {
	if dir == "" {
		return &Store{}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return &Store{}
	}
	return &Store{dir: dir, enabled: true}
}

// Enabled reports whether s reads and writes cache entries.
func (s *Store) Enabled() bool { return s != nil && s.enabled }

// Dir returns the root directory of s, or "" when disabled.
func (s *Store) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

func (s *Store) entryPath(namespace, key string) string {
	shard := "00"
	if len(key) >= 2 {
		shard = key[:2]
	}
	return filepath.Join(s.dir, namespace, shard, key)
}

// Has reports whether an entry for (namespace, key) exists on disk.
func (s *Store) Has(namespace, key string) bool {
	if !s.Enabled() || key == "" {
		return false
	}
	fi, err := os.Stat(s.entryPath(namespace, key))
	return err == nil && !fi.IsDir()
}

// Get returns the cached bytes for (namespace, key), or (nil, false) on miss
// or any I/O error.
func (s *Store) Get(namespace, key string) ([]byte, bool) {
	if !s.Enabled() || key == "" {
		return nil, false
	}
	data, err := os.ReadFile(s.entryPath(namespace, key))
	if err != nil {
		return nil, false
	}
	return data, true
}

// Put atomically writes data under (namespace, key). Errors are ignored so
// cache failures never break analysis.
func (s *Store) Put(namespace, key string, data []byte) {
	if !s.Enabled() || key == "" {
		return
	}
	dst := s.entryPath(namespace, key)
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return
	}
	ok = true
}

var (
	exeIDMu  sync.Mutex
	exeIDVal string
)

// ToolID returns a stable hex SHA-256 digest of the running executable.
// To keep warm runs fast, the hash is cached per (path, size, mtime) in s and
// memoized for the lifetime of the process.
func ToolID(s *Store) string {
	exeIDMu.Lock()
	if exeIDVal != "" {
		v := exeIDVal
		exeIDMu.Unlock()
		return v
	}
	exeIDMu.Unlock()

	exe, err := os.Executable()
	if err != nil {
		return "unknown-exe"
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return "unknown-exe"
	}
	statKey := HashStrings("exe-stat", exe, fmt.Sprintf("%d", fi.Size()), fmt.Sprintf("%d", fi.ModTime().UnixNano()))
	if raw, ok := s.Get("exeid", statKey); ok && len(raw) == 64 {
		id := string(raw)
		exeIDMu.Lock()
		exeIDVal = id
		exeIDMu.Unlock()
		return id
	}
	h := sha256.New()
	if f, err := os.Open(exe); err == nil {
		_, _ = io.Copy(h, f)
		_ = f.Close()
	} else {
		h.Write([]byte(statKey))
	}
	id := hex.EncodeToString(h.Sum(nil))
	s.Put("exeid", statKey, []byte(id))
	exeIDMu.Lock()
	exeIDVal = id
	exeIDMu.Unlock()
	return id
}

// buildEnvVars lists the environment variables that affect Go package loading,
// build tag selection, and type checking.
var buildEnvVars = []string{
	"GOOS", "GOARCH", "CGO_ENABLED", "GOFLAGS", "GOWORK", "GOTOOLCHAIN",
	"GOEXPERIMENT", "GOROOT", "GOPATH", "GOMODCACHE", "CGO_CFLAGS",
	"CGO_LDFLAGS", "GOARM", "GOAMD64", "GOARM64", "GO386", "GOMIPS",
	"GOPPC64", "GORISCV64", "GOWASM",
}

// EnvID returns a fast fingerprint of the Go build environment without
// spawning any subprocess.
func EnvID() string {
	h := sha256.New()
	fmt.Fprintf(h, "schema=%s\nruntime=%s\ngoos=%s\ngoarch=%s\n",
		SchemaVersion, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	for _, name := range buildEnvVars {
		if v, ok := os.LookupEnv(name); ok {
			fmt.Fprintf(h, "env:%s=%s\n", name, v)
		}
	}
	if goBin, err := exec.LookPath("go"); err == nil {
		if resolved, err := filepath.EvalSymlinks(goBin); err == nil {
			goBin = resolved
		}
		if fi, err := os.Stat(goBin); err == nil {
			fmt.Fprintf(h, "go=%s:%d:%d\n", goBin, fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// HashStrings returns a hex SHA-256 digest over length-prefixed strings.
func HashStrings(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s\n", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

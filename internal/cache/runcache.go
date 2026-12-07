package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const runNamespace = "runs-v1"

// sameTickWindow guards against rapid same-second / coarse-mtime edits in
// scripts and tests: any mutable file or watched directory modified within
// this window of manifest creation is verified by content/readdir, not mtime.
const sameTickWindow = 2 * time.Second

// WatchedDir records a directory whose relevant entries (subdirectories, .go
// files, go.mod, go.sum, go.work, effectgo.stubs) must remain unchanged for a
// whole-run manifest to stay valid.
type WatchedDir struct {
	Path    string
	MtimeNs int64
	Entries []string
}

// WatchedFile records a file that contributed to a cached run.
type WatchedFile struct {
	Path      string
	Size      int64
	MtimeNs   int64
	SHA256    string
	Immutable bool // true for files under GOMODCACHE / GOROOT
}

// RunManifest captures the verified inputs and exact outputs of one standalone
// CLI invocation.
type RunManifest struct {
	CreatedAtNs   int64
	WatchedDirs   []WatchedDir
	WatchedFiles  []WatchedFile
	NegativePaths []string // paths that did not exist during the run
	Stdout        []byte
	Stderr        []byte
	ExitCode      int
}

// RunResult is the replayed output of a verified RunManifest.
type RunResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// VerifyRun checks whether runKey has a valid, up-to-date RunManifest in s.
func VerifyRun(s *Store, runKey string) (*RunResult, bool) {
	raw, ok := s.Get(runNamespace, runKey)
	if !ok {
		return nil, false
	}
	var m RunManifest
	if err := gob.NewDecoder(bytes.NewReader(raw)).Decode(&m); err != nil {
		return nil, false
	}
	if !verifyManifest(&m) {
		return nil, false
	}
	return &RunResult{
		Stdout:   m.Stdout,
		Stderr:   m.Stderr,
		ExitCode: m.ExitCode,
	}, true
}

// SaveRun stores m in s under runKey.
func SaveRun(s *Store, runKey string, m *RunManifest) {
	if !s.Enabled() || m == nil {
		return
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(m); err != nil {
		return
	}
	s.Put(runNamespace, runKey, buf.Bytes())
}

func verifyManifest(m *RunManifest) bool {
	cutoff := m.CreatedAtNs - int64(sameTickWindow)

	for _, p := range m.NegativePaths {
		_, err := os.Stat(p)
		if !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}

	for _, d := range m.WatchedDirs {
		fi, err := os.Stat(d.Path)
		if err != nil || !fi.IsDir() {
			return false
		}
		mtime := fi.ModTime().UnixNano()
		if mtime != d.MtimeNs || mtime >= cutoff {
			entries, ok := listRelevantDirEntries(d.Path)
			if !ok || !slices.Equal(entries, d.Entries) {
				return false
			}
		}
	}

	for _, f := range m.WatchedFiles {
		fi, err := os.Stat(f.Path)
		if err != nil || fi.IsDir() || fi.Size() != f.Size {
			return false
		}
		mtime := fi.ModTime().UnixNano()
		if mtime != f.MtimeNs || (!f.Immutable && mtime >= cutoff) {
			sum, ok := FileSHA256(f.Path)
			if !ok || sum != f.SHA256 {
				return false
			}
		}
	}

	return true
}

// SnapshotDir captures a WatchedDir entry for dir.
func SnapshotDir(dir string) (WatchedDir, bool) {
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return WatchedDir{}, false
	}
	entries, ok := listRelevantDirEntries(dir)
	if !ok {
		return WatchedDir{}, false
	}
	return WatchedDir{
		Path:    dir,
		MtimeNs: fi.ModTime().UnixNano(),
		Entries: entries,
	}, true
}

// SnapshotFile captures a WatchedFile entry for path. If data is non-nil it is
// hashed directly instead of re-reading from disk.
func SnapshotFile(path string, data []byte, immutable bool) (WatchedFile, bool) {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return WatchedFile{}, false
	}
	var sum string
	if data != nil {
		h := sha256.Sum256(data)
		sum = hex.EncodeToString(h[:])
	} else {
		var ok bool
		sum, ok = FileSHA256(path)
		if !ok {
			return WatchedFile{}, false
		}
	}
	return WatchedFile{
		Path:      path,
		Size:      fi.Size(),
		MtimeNs:   fi.ModTime().UnixNano(),
		SHA256:    sum,
		Immutable: immutable,
	}, true
}

// FileSHA256 reads path and returns its lowercase hex SHA-256 digest.
func FileSHA256(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:]), true
}

// listRelevantDirEntries returns sorted names of subdirectories and Go/module/
// stub files inside dir so that adding, deleting, or renaming a Go file or
// subpackage invalidates the cached manifest.
func listRelevantDirEntries(dir string) ([]string, bool) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	var out []string
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() {
			if name == ".git" || name == "node_modules" || name == "testdata" {
				continue
			}
			out = append(out, "d:"+name)
			continue
		}
		if isRelevantFile(name) {
			out = append(out, "f:"+name)
		}
	}
	slices.Sort(out)
	return out, true
}

func isRelevantFile(name string) bool {
	if strings.HasSuffix(name, ".go") || strings.HasSuffix(name, ".s") || strings.HasSuffix(name, ".c") || strings.HasSuffix(name, ".h") {
		return true
	}
	switch name {
	case "go.mod", "go.sum", "go.work", "go.work.sum", "effectgo.stubs", "modules.txt":
		return true
	}
	return false
}

// WalkModuleDirs collects WatchedDir snapshots for root and all non-skipped
// subdirectories below it (excluding .git, node_modules, testdata, and nested
// modules that have their own go.mod).
func WalkModuleDirs(root string) ([]WatchedDir, bool) {
	var dirs []WatchedDir
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if p != root {
			if name == ".git" || name == "node_modules" || name == "testdata" || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			if _, statErr := os.Stat(filepath.Join(p, "go.mod")); statErr == nil {
				return filepath.SkipDir
			}
		}
		snap, ok := SnapshotDir(p)
		if !ok {
			return fs.ErrNotExist
		}
		dirs = append(dirs, snap)
		return nil
	})
	if err != nil {
		return nil, false
	}
	return dirs, true
}

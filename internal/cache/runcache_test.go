package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunManifestHitAndInvalidation(t *testing.T) {
	s := OpenDir(t.TempDir())
	mod := t.TempDir()
	goFile := filepath.Join(mod, "a.go")
	if err := os.WriteFile(goFile, []byte("package a\nfunc F() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	negStub := filepath.Join(mod, "effectgo.stubs")

	dirs, ok := WalkModuleDirs(mod)
	if !ok {
		t.Fatal("WalkModuleDirs failed")
	}
	wf, ok := SnapshotFile(goFile, nil, false)
	if !ok {
		t.Fatal("SnapshotFile failed")
	}

	key := HashStrings("run-test", mod)
	m := &RunManifest{
		CreatedAtNs:   time.Now().UnixNano(),
		WatchedDirs:   dirs,
		WatchedFiles:  []WatchedFile{wf},
		NegativePaths: []string{negStub},
		Stdout:        []byte("out"),
		Stderr:        []byte("err"),
		ExitCode:      3,
	}
	SaveRun(s, key, m)

	// Immediate hit.
	res, ok := VerifyRun(s, key)
	if !ok || string(res.Stdout) != "out" || string(res.Stderr) != "err" || res.ExitCode != 3 {
		t.Fatalf("VerifyRun = (%+v, %v), want hit", res, ok)
	}

	// Same-second / same-size in-place edit MUST invalidate even with identical mtime.
	origTime := time.Unix(0, wf.MtimeNs)
	if err := os.WriteFile(goFile, []byte("package a\nfunc G() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(goFile, origTime, origTime)
	if _, ok := VerifyRun(s, key); ok {
		t.Fatal("same-second same-size edit was not detected as a cache miss")
	}

	// Restore original content -> valid again.
	if err := os.WriteFile(goFile, []byte("package a\nfunc F() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := VerifyRun(s, key); !ok {
		t.Fatal("expected hit after restoring exact content")
	}

	// Adding a new .go file MUST invalidate via WatchedDirs.
	newFile := filepath.Join(mod, "b.go")
	if err := os.WriteFile(newFile, []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := VerifyRun(s, key); ok {
		t.Fatal("adding b.go was not detected as a cache miss")
	}
	_ = os.Remove(newFile)
	if _, ok := VerifyRun(s, key); !ok {
		t.Fatal("expected hit after removing b.go")
	}

	// Creating a NegativePath (effectgo.stubs) MUST invalidate.
	if err := os.WriteFile(negStub, []byte("effects a.F pure\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := VerifyRun(s, key); ok {
		t.Fatal("creating effectgo.stubs was not detected as a cache miss")
	}
}

func TestRunManifestCorruptEntryFallsBackToMiss(t *testing.T) {
	s := OpenDir(t.TempDir())
	key := HashStrings("corrupt")
	s.Put(runNamespace, key, []byte("not-valid-gob"))
	if _, ok := VerifyRun(s, key); ok {
		t.Fatal("corrupt manifest must return miss")
	}
}

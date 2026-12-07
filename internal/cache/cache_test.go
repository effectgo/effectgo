package cache

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestStorePutGetAndDisabled(t *testing.T) {
	s := OpenDir(t.TempDir())
	if !s.Enabled() {
		t.Fatal("expected enabled store")
	}
	key := HashStrings("k1")
	if _, ok := s.Get("ns", key); ok {
		t.Fatal("expected miss before Put")
	}
	want := []byte("hello world")
	s.Put("ns", key, want)
	got, ok := s.Get("ns", key)
	if !ok || !bytes.Equal(got, want) {
		t.Fatalf("Get = (%q, %v), want (%q, true)", got, ok, want)
	}

	// Disabled via env.
	t.Setenv(EnvDisable, "off")
	off := Open(false)
	if off.Enabled() {
		t.Fatal("expected disabled store when EFFECTGO_CACHE=off")
	}
	off.Put("ns", key, want)
	if _, ok := off.Get("ns", key); ok {
		t.Fatal("disabled store must always miss")
	}
}

func TestStoreGracefulOnUnwritablePath(t *testing.T) {
	// A regular file cannot be a directory.
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := OpenDir(file)
	if s.Enabled() {
		t.Fatal("expected disabled store for file path")
	}
	s.Put("ns", "abcd", []byte("data"))
	if _, ok := s.Get("ns", "abcd"); ok {
		t.Fatal("expected miss on disabled store")
	}
}

func TestToolIDAndEnvID(t *testing.T) {
	s := OpenDir(t.TempDir())
	id1 := ToolID(s)
	id2 := ToolID(s)
	if len(id1) != 64 || id1 != id2 {
		t.Fatalf("ToolID unstable: %q vs %q", id1, id2)
	}
	env1 := EnvID()
	t.Setenv("GOOS", "linux")
	env2 := EnvID()
	t.Setenv("GOOS", "darwin")
	env3 := EnvID()
	if env1 == "" || env2 == env3 {
		t.Fatalf("EnvID did not react to GOOS change: %q vs %q", env2, env3)
	}
}

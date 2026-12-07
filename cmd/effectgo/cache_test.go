package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runInWithEnv(t *testing.T, bin, dir string, extraEnv []string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	env := append(os.Environ(), "GOFLAGS=-buildvcs=false", "EFFECTGO_STUBS=")
	cmd.Env = append(env, extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("running %s %v: %v", bin, args, err)
	}
	return stdout.String(), stderr.String(), code
}

func TestStandaloneCacheSoundness(t *testing.T) {
	bin := buildEffectgo(t)
	cacheDir := t.TempDir()
	cacheEnv := []string{"EFFECTGO_CACHE_DIR=" + cacheDir}

	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/cachetest\n\ngo 1.26.0\n")
	write("leaf/leaf.go", "package leaf\nfunc Now() int { return 1 }\n")
	write("app/app.go", "package app\nimport \"example.com/cachetest/leaf\"\n//effectgo:pure\nfunc Run() int { return leaf.Now() }\n")

	// 1. Cold run vs warm run vs -nocache must be byte-identical.
	outCold, errCold, codeCold := runInWithEnv(t, bin, dir, cacheEnv, "./...")
	if codeCold != 0 {
		t.Fatalf("cold clean run: exit %d, stderr:\n%s", codeCold, errCold)
	}
	outWarm, errWarm, codeWarm := runInWithEnv(t, bin, dir, cacheEnv, "./...")
	if outWarm != outCold || errWarm != errCold || codeWarm != codeCold {
		t.Fatalf("warm differs from cold:\ncold=(%d, %q, %q)\nwarm=(%d, %q, %q)", codeCold, outCold, errCold, codeWarm, outWarm, errWarm)
	}
	outNoCache, errNoCache, codeNoCache := runInWithEnv(t, bin, dir, cacheEnv, "-nocache", "./...")
	if outNoCache != outCold || errNoCache != errCold || codeNoCache != codeCold {
		t.Fatalf("-nocache differs from cached:\ncold=(%d, %q, %q)\nnocache=(%d, %q, %q)", codeCold, outCold, errCold, codeNoCache, outNoCache, errNoCache)
	}

	// 2. Rapid same-second edit to leaf/leaf.go must invalidate both Layer 3 and Layer 2.
	write("leaf/leaf.go", "package leaf\nimport \"time\"\nfunc Now() int { return time.Now().Second() }\n")
	_, errEdit, codeEdit := runInWithEnv(t, bin, dir, cacheEnv, "./...")
	if codeEdit != 3 || !strings.Contains(errEdit, "Run is declared //effectgo:pure but has effect time") {
		t.Fatalf("edit did not invalidate cache: exit %d, stderr:\n%s", codeEdit, errEdit)
	}
	// Warm replay of dirty run must match byte-for-byte.
	_, errEditWarm, codeEditWarm := runInWithEnv(t, bin, dir, cacheEnv, "./...")
	if codeEditWarm != codeEdit || errEditWarm != errEdit {
		t.Fatalf("warm dirty replay differs: (%d, %q) vs (%d, %q)", codeEditWarm, errEditWarm, codeEdit, errEdit)
	}

	// 3. Adding effectgo.stubs that overrides leaf.Now to pure must invalidate immediately.
	write("effectgo.stubs", "effects example.com/cachetest/leaf.Now pure\n")
	_, errStub, codeStub := runInWithEnv(t, bin, dir, cacheEnv, "./...")
	if codeStub != 0 {
		t.Fatalf("adding effectgo.stubs did not invalidate: exit %d, stderr:\n%s", codeStub, errStub)
	}
	// Editing effectgo.stubs back to time must invalidate immediately.
	write("effectgo.stubs", "effects example.com/cachetest/leaf.Now time\n")
	_, errStub2, codeStub2 := runInWithEnv(t, bin, dir, cacheEnv, "./...")
	if codeStub2 != 3 {
		t.Fatalf("editing effectgo.stubs did not invalidate: exit %d, stderr:\n%s", codeStub2, errStub2)
	}
	if err := os.Remove(filepath.Join(dir, "effectgo.stubs")); err != nil {
		t.Fatal(err)
	}

	// 4. Adding a new subpackage under ./... must invalidate Layer 3.
	write("extra/extra.go", "package extra\nimport \"time\"\n//effectgo:pure\nfunc Bad() { _ = time.Now() }\n")
	_, errAdd, codeAdd := runInWithEnv(t, bin, dir, cacheEnv, "./...")
	if codeAdd != 3 || !strings.Contains(errAdd, "Bad is declared //effectgo:pure") {
		t.Fatalf("adding new subpackage did not invalidate: exit %d, stderr:\n%s", codeAdd, errAdd)
	}

	// 5. Removing that subpackage must invalidate Layer 3.
	if err := os.RemoveAll(filepath.Join(dir, "extra")); err != nil {
		t.Fatal(err)
	}
	_, errDel, codeDel := runInWithEnv(t, bin, dir, cacheEnv, "./...")
	if codeDel != 3 || strings.Contains(errDel, "Bad is declared") {
		t.Fatalf("deleting subpackage did not invalidate: exit %d, stderr:\n%s", codeDel, errDel)
	}

	// 6. Flag isolation: -json and -effects.report must not collide with default text entry.
	outJSON, errJSON, codeJSON := runInWithEnv(t, bin, dir, cacheEnv, "-json", "./...")
	if codeJSON != 0 || !strings.Contains(outJSON, "Run is declared //effectgo:pure") || !strings.Contains(errJSON, "1 finding") {
		t.Fatalf("-json run unexpected: exit=%d stdout=%q stderr=%q", codeJSON, outJSON, errJSON)
	}
	_, errRep, codeRep := runInWithEnv(t, bin, dir, cacheEnv, "-effects.report", "./...")
	if codeRep != 3 || !strings.Contains(errRep, "effects of Run:") {
		t.Fatalf("-effects.report run unexpected: exit=%d stderr=%q", codeRep, errRep)
	}

	// 7. Unwritable cache directory and EFFECTGO_CACHE=off must degrade gracefully.
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, errUnw, codeUnw := runInWithEnv(t, bin, dir, []string{"EFFECTGO_CACHE_DIR=" + notADir}, "./...")
	if codeUnw != codeEdit || errUnw != errEdit {
		t.Fatalf("unwritable cache dir broke output: (%d, %q) vs (%d, %q)", codeUnw, errUnw, codeEdit, errEdit)
	}
	_, errOff, codeOff := runInWithEnv(t, bin, dir, []string{"EFFECTGO_CACHE=off", "EFFECTGO_CACHE_DIR=" + cacheDir}, "./...")
	if codeOff != codeEdit || errOff != errEdit {
		t.Fatalf("EFFECTGO_CACHE=off broke output: (%d, %q) vs (%d, %q)", codeOff, errOff, codeEdit, errEdit)
	}
}

func TestStandaloneCacheGoWorkAndVendor(t *testing.T) {
	bin := buildEffectgo(t)
	cacheDir := t.TempDir()
	cacheEnv := []string{"EFFECTGO_CACHE_DIR=" + cacheDir}

	// Part A: go.work in parent directory of workspace member.
	ws := t.TempDir()
	write := func(root, rel, body string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(ws, "dep/go.mod", "module example.com/dep\n\ngo 1.26.0\n")
	write(ws, "dep/dep.go", "package dep\nfunc Val() int { return 1 }\n")
	write(ws, "dep2/go.mod", "module example.com/dep\n\ngo 1.26.0\n")
	write(ws, "dep2/dep.go", "package dep\nimport \"time\"\nfunc Val() int { return time.Now().Second() }\n")
	write(ws, "app/go.mod", "module example.com/app\n\ngo 1.26.0\n\nrequire example.com/dep v0.0.0\n")
	write(ws, "app/app.go", "package app\nimport \"example.com/dep\"\n//effectgo:pure\nfunc Run() int { return dep.Val() }\n")
	write(ws, "go.work", "go 1.26.0\n\nuse (\n\t./app\n\t./dep\n)\n")

	appDir := filepath.Join(ws, "app")
	wsEnv := append([]string{"GOWORK=auto"}, cacheEnv...)
	_, err1, code1 := runInWithEnv(t, bin, appDir, wsEnv, "./...")
	if code1 != 0 {
		t.Fatalf("initial go.work run failed: exit %d, stderr:\n%s", code1, err1)
	}
	// Point parent go.work to ./dep2 (which calls time.Now) -> must invalidate!
	write(ws, "go.work", "go 1.26.0\n\nuse (\n\t./app\n\t./dep2\n)\n")
	_, err2, code2 := runInWithEnv(t, bin, appDir, wsEnv, "./...")
	if code2 != 3 || !strings.Contains(err2, "Run is declared //effectgo:pure but has effect time") {
		t.Fatalf("editing parent go.work served stale cache: exit %d, stderr:\n%s", code2, err2)
	}

	// Part B: vendored dependency edited in-place.
	vmod := t.TempDir()
	write(vmod, "go.mod", "module example.com/vmod\n\ngo 1.26.0\n\nrequire example.com/vdep v1.0.0\n")
	write(vmod, "vendor/modules.txt", "# example.com/vdep v1.0.0\n## explicit; go 1.26\nexample.com/vdep\n")
	write(vmod, "vendor/example.com/vdep/vdep.go", "package vdep\nfunc Val() int { return 1 }\n")
	write(vmod, "main.go", "package vmod\nimport \"example.com/vdep\"\n//effectgo:pure\nfunc Run() int { return vdep.Val() }\n")

	vEnv := append([]string{"GOWORK=off", "GOFLAGS=-buildvcs=false -mod=vendor"}, cacheEnv...)
	_, verr1, vcode1 := runInWithEnv(t, bin, vmod, vEnv, "./...")
	if vcode1 != 0 {
		t.Fatalf("initial vendor run failed: exit %d, stderr:\n%s", vcode1, verr1)
	}
	// Edit vendored file in-place -> must invalidate!
	write(vmod, "vendor/example.com/vdep/vdep.go", "package vdep\nimport \"time\"\nfunc Val() int { return time.Now().Second() }\n")
	_, verr2, vcode2 := runInWithEnv(t, bin, vmod, vEnv, "./...")
	if vcode2 != 3 || !strings.Contains(verr2, "Run is declared //effectgo:pure but has effect time") {
		t.Fatalf("editing vendor file served stale cache: exit %d, stderr:\n%s", vcode2, verr2)
	}
}

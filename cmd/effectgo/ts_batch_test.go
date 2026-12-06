package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTSBatchMatchesSeparateRuns pins the batch contract: one `ts -batch` run
// writes, for every client, exactly the bytes a separate `ts -name -o` run for
// the same packages writes. The groups overlap the way a real server does: one
// client spans two packages, one root imports another group's root, and one
// client spans two modules where one root imports the other.
func TestTSBatchMatchesSeparateRuns(t *testing.T) {
	bin := buildEffectgo(t)
	dir := batchModule(t)
	for _, out := range []string{"separate", "batch"} {
		if err := os.Mkdir(filepath.Join(dir, out), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	clients := []struct {
		name     string
		patterns []string
	}{
		{"orders", []string{"./orders"}},
		{"users", []string{"./users"}},
		{"both", []string{"./users", "./orders"}},
		{"server", []string{"./server"}},
		{"twomod", []string{"./users", "example.com/lib"}},
	}
	var manifest strings.Builder
	manifest.WriteString("# name output patterns\n\n")
	want := map[string]string{}
	for _, c := range clients {
		out := filepath.Join("separate", c.name+".gen.ts")
		args := append([]string{"ts", "-name", c.name, "-o", out}, c.patterns...)
		if _, stderr, code := runIn(t, bin, dir, args...); code != 0 {
			t.Fatalf("separate %s: exit %d: %s", c.name, code, stderr)
		}
		want[c.name] = readFile(t, filepath.Join(dir, out))
		fmt.Fprintf(&manifest, "%s batch/%s.gen.ts %s\n", c.name, c.name, strings.Join(c.patterns, " "))
	}
	writeFile(t, filepath.Join(dir, "clients.txt"), manifest.String())

	stdout, stderr, code := runIn(t, bin, dir, "ts", "-batch", "clients.txt")
	if code != 0 || stdout != "" {
		t.Fatalf("batch: exit %d, stdout=%q stderr=%s", code, stdout, stderr)
	}
	for _, c := range clients {
		if got := readFile(t, filepath.Join(dir, "batch", c.name+".gen.ts")); got != want[c.name] {
			t.Errorf("%s: batch output differs from a separate run\n--- separate\n%s\n--- batch\n%s", c.name, want[c.name], got)
		}
	}
}

// TestTSBatchRejectsBadInput covers the exits: a malformed manifest or one used
// with -o, -name or package patterns is a usage error (2) and writes nothing; a
// client whose packages do not load fails the run (1) and writes no client.
func TestTSBatchRejectsBadInput(t *testing.T) {
	bin := buildEffectgo(t)
	dir := batchModule(t)
	for _, tc := range []struct {
		manifest string
		args     []string
		code     int
		message  string
	}{
		{"orders out.gen.ts\n", nil, 2, "line 1"},
		{"orders out.gen.ts ./orders\norders other.gen.ts ./users\n", nil, 2, `client "orders" is listed twice`},
		{"orders out.gen.ts ./orders\nusers out.gen.ts ./users\n", nil, 2, `output "out.gen.ts" is listed twice`},
		{"", nil, 2, "lists no clients"},
		{"orders out.gen.ts ./orders\n", []string{"-o", "x.ts"}, 2, "-batch"},
		{"orders out.gen.ts ./orders\n", []string{"-name", "x"}, 2, "-batch"},
		{"orders out.gen.ts ./orders\n", []string{"./users"}, 2, "-batch"},
		{"orders out.gen.ts ./orders\nmissing missing.gen.ts ./missing\n", nil, 1, "missing"},
		{"orders out.gen.ts ./orders\nbad other.gen.ts ./bad\n", nil, 1, "bad:"},
		{"orders out.gen.ts ./orders\nusers ./out.gen.ts ./users\n", nil, 2, `output "./out.gen.ts" is listed twice`},
	} {
		writeFile(t, filepath.Join(dir, "clients.txt"), tc.manifest)
		// Flags go before -batch, package patterns after it.
		args := []string{"ts", "-batch", "clients.txt"}
		if len(tc.args) > 0 && strings.HasPrefix(tc.args[0], "-") {
			args = append(append([]string{"ts"}, tc.args...), "-batch", "clients.txt")
		} else {
			args = append(args, tc.args...)
		}
		_, stderr, code := runIn(t, bin, dir, args...)
		if code != tc.code || !strings.Contains(stderr, tc.message) {
			t.Errorf("manifest %q args %v: exit %d, want %d with %q; stderr=%s", tc.manifest, tc.args, code, tc.code, tc.message, stderr)
		}
		for _, name := range []string{"out.gen.ts", "other.gen.ts", "missing.gen.ts", "x.ts"} {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				t.Errorf("manifest %q args %v: %s was written", tc.manifest, tc.args, name)
				os.Remove(filepath.Join(dir, name))
			}
		}
	}
}

// batchModule writes a module with two route packages sharing a DTO package, a
// server package that imports one of them and adds its own route, a package
// whose route cannot be generated, and a second module that users imports.
func batchModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runtimeDir, err := filepath.Abs("../../rt")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":     fmt.Sprintf("module example.com/batch\n\ngo 1.27.0\n\nrequire github.com/effectgo/effectgo/rt v0.0.0\nreplace github.com/effectgo/effectgo/rt => %s\nrequire example.com/lib v0.0.0\nreplace example.com/lib => ./lib\n", filepath.ToSlash(runtimeDir)),
		"lib/go.mod": "module example.com/lib\n\ngo 1.26.0\n",
		"lib/lib.go": "package lib\n\nconst Greeting = \"hi\"\n",
		"bad/routes.go": `package bad

import (
	"context"

	"github.com/effectgo/effectgo/rt/web"
)

type Out struct {
	C chan int ` + "`json:\"c\"`" + `
}

func Get(context.Context, web.NoInput) (Out, error) { return Out{}, nil }

func Register(r *web.Router) { web.Get(r, "/bad", Get) }
`,
		"dto/dto.go": "package dto\n\ntype Order struct {\n\tID int64 `json:\"id\"`\n\tNote *string `json:\"note,omitempty\"`\n}\n\ntype User struct {\n\tName string `json:\"name\"`\n\tOrders []Order `json:\"orders\"`\n}\n",
		"orders/routes.go": `package orders

import (
	"context"

	"example.com/batch/dto"
	"github.com/effectgo/effectgo/rt/web"
)

type Query struct {
	Page int ` + "`query:\"page\"`" + `
}

func List(context.Context, Query) ([]dto.Order, error) { return nil, nil }

func Register(r *web.Router) { web.Get(r, "/orders", List) }
`,
		"users/routes.go": `package users

import (
	"context"

	"example.com/batch/dto"
	"example.com/lib"
	"github.com/effectgo/effectgo/rt/web"
)

func Me(context.Context, web.NoInput) (dto.User, error) { return dto.User{Name: lib.Greeting}, nil }

func Register(r *web.Router) { web.Get(r, "/me", Me) }
`,
		"server/routes.go": `package server

import (
	"context"

	"example.com/batch/orders"
	"github.com/effectgo/effectgo/rt/web"
)

type Health struct {
	OK bool ` + "`json:\"ok\"`" + `
}

func Check(context.Context, web.NoInput) (Health, error) { return Health{OK: true}, nil }

func Register(r *web.Router) {
	orders.Register(r)
	web.Get(r, "/health", Check)
}
`,
	}
	for name, body := range files {
		writeFile(t, filepath.Join(dir, name), body)
	}
	return dir
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

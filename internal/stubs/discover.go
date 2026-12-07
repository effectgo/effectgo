package stubs

// Which stub files an analysis reads, decided per analyzed package:
//
//   - -stubs, or $EFFECTGO_STUBS when -stubs is empty: exactly those files.
//     Nothing else is read (this is the explicit configuration, as before).
//   - otherwise (zero configuration): the stub files shipped inside the binary
//     (the embedded *.stubs of the stubs package), then the project file
//     <module root>/effectgo.stubs, when the module of the analyzed code has one.
//
// The module root is the nearest directory at or above the analyzed file that
// holds a go.mod. Files outside any module have no project file.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"

	shipped "github.com/effectgo/effectgo/stubs"
)

// ProjectFile is the name of the stub file that a module keeps at its root.
const ProjectFile = "effectgo.stubs"

// ShippedPrefix marks the names of the shipped files in error messages and in
// the vet identity, so they cannot be mistaken for files on disk.
const ShippedPrefix = "effectgo:"

// IsShipped reports whether a rule's file name (Rule.File) is one of the stub
// files embedded in the binary.
func IsShipped(name string) bool {
	return strings.HasPrefix(name, ShippedPrefix)
}

// Where renders a rule's position for a message: stubs/<file>:<line> for a
// shipped file (the file of the repository, whose name is the base name), else
// the path and line as given.
func Where(name string, line int) string {
	if IsShipped(name) {
		return fmt.Sprintf("stubs/%s:%d", strings.TrimPrefix(name, ShippedPrefix), line)
	}
	return fmt.Sprintf("%s:%d", name, line)
}

// Source is one stub file: its name (a path, or ShippedPrefix plus the base
// name of a shipped file) and its text.
type Source struct {
	Name string
	Data []byte
}

// Configured reports whether the stub files are given explicitly (-stubs or
// $EFFECTGO_STUBS). When it is false, the zero-configuration set is used.
func Configured() bool {
	return len(Paths()) > 0
}

var loadShippedSources = sync.OnceValues(func() ([]Source, error) {
	files, err := shipped.Files()
	if err != nil {
		return nil, err
	}
	out := make([]Source, len(files))
	for i, f := range files {
		out[i] = Source{Name: ShippedPrefix + f.Name, Data: f.Data}
	}
	return out, nil
})

type shippedParsedData struct {
	rules  []Rule
	digest string
}

var loadShippedParsed = sync.OnceValues(func() (shippedParsedData, error) {
	srcs, err := loadShippedSources()
	if err != nil {
		return shippedParsedData{}, err
	}
	var all []Rule
	for _, s := range srcs {
		rules, err := Parse(s.Name, s.Data)
		if err != nil {
			return shippedParsedData{}, err
		}
		all = append(all, rules...)
	}
	return shippedParsedData{rules: all, digest: SourcesDigest(srcs)}, nil
})

type parseCacheKey struct {
	name string
	sum  [32]byte
}

type parseCacheVal struct {
	rules []Rule
	err   error
}

var (
	parsedFileCache    sync.Map // parseCacheKey -> parseCacheVal
	combinedRulesCache sync.Map // digest string -> []Rule
)

func parseCached(name string, data []byte) ([]Rule, error) {
	k := parseCacheKey{name: name, sum: sha256.Sum256(data)}
	if v, ok := parsedFileCache.Load(k); ok {
		e := v.(parseCacheVal)
		return e.rules, e.err
	}
	rules, err := Parse(name, data)
	parsedFileCache.Store(k, parseCacheVal{rules: rules, err: err})
	return rules, err
}

// SourcesDigest returns a stable hex SHA-256 digest of srcs's names and bytes.
func SourcesDigest(srcs []Source) string {
	h := sha256.New()
	for _, s := range srcs {
		fmt.Fprintf(h, "stub %q %d\n", s.Name, len(s.Data))
		h.Write(s.Data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Sources returns the stub files for the analysis of the code at p, which is a
// file or a directory. See the comment at the top of this file.
func Sources(p string) ([]Source, error) {
	if Configured() {
		var out []Source
		for _, name := range Paths() {
			data, err := os.ReadFile(name)
			if err != nil {
				return nil, fmt.Errorf("stub file: %w", err)
			}
			out = append(out, Source{Name: name, Data: data})
		}
		return out, nil
	}
	base, err := loadShippedSources()
	if err != nil {
		return nil, err
	}
	out := make([]Source, len(base), len(base)+1)
	copy(out, base)
	root := ModuleRoot(p)
	if root == "" {
		return out, nil
	}
	name := filepath.Join(root, ProjectFile)
	data, err := os.ReadFile(name)
	switch {
	case err == nil:
		out = append(out, Source{Name: name, Data: data})
	case errors.Is(err, fs.ErrNotExist):
	default:
		return nil, fmt.Errorf("stub file: %w", err)
	}
	return out, nil
}

// RulesAndDigestFor parses the stub files of Sources(p) and returns the parsed
// rules along with a content digest identifying that exact stub set. Shipped
// stubs are parsed once per process; external and project stub files are cached
// by name and content hash. Returned slices must be treated as read-only.
func RulesAndDigestFor(p string) ([]Rule, string, error) {
	if !Configured() {
		sp, err := loadShippedParsed()
		if err != nil {
			return nil, "", err
		}
		root := ModuleRoot(p)
		if root == "" {
			return sp.rules, sp.digest, nil
		}
		name := filepath.Join(root, ProjectFile)
		data, err := os.ReadFile(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return sp.rules, sp.digest, nil
		case err != nil:
			return nil, "", fmt.Errorf("stub file: %w", err)
		}
		h := sha256.New()
		h.Write([]byte(sp.digest))
		fmt.Fprintf(h, "\nproject %q %d\n", name, len(data))
		h.Write(data)
		digest := hex.EncodeToString(h.Sum(nil))
		if v, ok := combinedRulesCache.Load(digest); ok {
			return v.([]Rule), digest, nil
		}
		projRules, err := parseCached(name, data)
		if err != nil {
			return nil, "", err
		}
		all := make([]Rule, 0, len(sp.rules)+len(projRules))
		all = append(all, sp.rules...)
		all = append(all, projRules...)
		combinedRulesCache.Store(digest, all)
		return all, digest, nil
	}
	srcs, err := Sources(p)
	if err != nil {
		return nil, "", err
	}
	digest := SourcesDigest(srcs)
	if v, ok := combinedRulesCache.Load(digest); ok {
		return v.([]Rule), digest, nil
	}
	var all []Rule
	for _, s := range srcs {
		rules, err := parseCached(s.Name, s.Data)
		if err != nil {
			return nil, "", err
		}
		all = append(all, rules...)
	}
	combinedRulesCache.Store(digest, all)
	return all, digest, nil
}

// RulesAndDigestForPass is RulesAndDigestFor for the package of an analysis pass.
func RulesAndDigestForPass(pass *analysis.Pass) ([]Rule, string, error) {
	return RulesAndDigestFor(PassPath(pass))
}

// RulesFor parses the stub files of Sources(p). Malformed rules are errors
// that name the file and the line.
func RulesFor(p string) ([]Rule, error) {
	rules, _, err := RulesAndDigestFor(p)
	return rules, err
}

// RulesForPass is RulesFor for the package of an analysis pass. A pass without
// files falls back to the working directory.
func RulesForPass(pass *analysis.Pass) ([]Rule, error) {
	rules, _, err := RulesAndDigestForPass(pass)
	return rules, err
}

// PassPath is the path of one file of the pass's package, or "." when the pass
// has none.
func PassPath(pass *analysis.Pass) string {
	if len(pass.Files) > 0 {
		if name := pass.Fset.Position(pass.Files[0].Pos()).Filename; name != "" {
			return name
		}
	}
	return "."
}

// ModuleRoot returns the directory of the nearest go.mod at or above p (a file
// or a directory), or "" when there is none.
func ModuleRoot(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	dir := abs
	if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
		dir = filepath.Dir(abs)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

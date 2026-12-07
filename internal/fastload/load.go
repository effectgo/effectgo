// Package fastload loads Go packages selectively: non-root standard library
// packages (and any non-root dependency whose analysis facts are already cached)
// are loaded from cached gcexportdata or signature-only type checking
// (IgnoreFuncBodies: true, TypesInfo: nil) instead of parsing and type-checking
// their full function bodies via packages.LoadAllSyntax.
//
// Standard-library detection uses internal/goroot's layout detector, never
// $GOROOT. Metadata loading never passes -export=true to go list, so cold
// GOCACHE runs never trigger go tool compile.
package fastload

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/packages"

	"github.com/effectgo/effectgo/internal/cache"
	"github.com/effectgo/effectgo/internal/goroot"
)

const exportNamespace = "export-v1"

// Options controls selective package loading.
type Options struct {
	Dir   string
	Tests bool
	Store *cache.Store
	EnvID string // optional precomputed cache.EnvID()
	// SkipBody reports whether package p may be loaded via export data /
	// signature-only type checking (no Syntax, no TypesInfo). When nil, only
	// non-root standard-library packages skip bodies.
	//
	// SkipBody is called after p's direct imports are loaded and p's SourceHash
	// and ExportKey are populated. metaOf returns the PkgMeta of p or any of
	// its already-loaded transitive dependencies. For root packages it is
	// called only when AllowRootSkip is true.
	SkipBody      func(p *packages.Package, metaOf func(*packages.Package) *PkgMeta) bool
	AllowRootSkip bool
}

// PkgMeta holds deterministic content fingerprints computed for each package
// during loading so downstream caches (Layer 2 and Layer 3) can reuse them
// without re-reading source files.
type PkgMeta struct {
	IsRoot     bool
	IsStd      bool
	ExportOnly bool
	SourceHash string                       // content/stat hash of CompiledGoFiles + GoVersion + ImportMap
	ExportKey  string                       // cache key for gcexportdata (includes direct import ExportKeys)
	DepOrder   []string
	FileSnaps  map[string]cache.WatchedFile // pre-analysis snapshots of CompiledGoFiles (non-std)
}

// Result is returned by Load.
type Result struct {
	Initial []*packages.Package
	Fset    *token.FileSet
	Meta    map[*packages.Package]*PkgMeta
}

// Load runs metadata-only packages.Load and then populates Types (and Syntax +
// TypesInfo for packages that need full body analysis) in parallel bottom-up
// order.
func Load(opts Options, patterns ...string) (*Result, error) {
	mode := packages.NeedName |
		packages.NeedFiles |
		packages.NeedCompiledGoFiles |
		packages.NeedImports |
		packages.NeedDeps |
		packages.NeedTypesSizes |
		packages.NeedModule |
		packages.NeedForTest

	cfg := &packages.Config{
		Mode:  mode,
		Dir:   opts.Dir,
		Tests: opts.Tests,
	}
	initial, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, err
	}
	if len(initial) == 0 {
		return &Result{Initial: initial, Fset: token.NewFileSet(), Meta: map[*packages.Package]*PkgMeta{}}, nil
	}

	envID := opts.EnvID
	if envID == "" {
		envID = cache.EnvID()
	}

	ld := &loader{
		opts:       opts,
		envID:      envID,
		fset:       token.NewFileSet(),
		roots:      map[*packages.Package]bool{},
		nodes:      map[*packages.Package]*pkgNode{},
		parseCache: map[string]*parseEntry{},
		cpuSem:     make(chan struct{}, max(1, runtime.GOMAXPROCS(0))),
	}

	for _, p := range initial {
		ld.roots[p] = true
	}

	// Collect all reachable packages and initialize nodes before launching
	// goroutines so ld.nodes is read-only during parallel loading.
	var all []*packages.Package
	var collect func(p *packages.Package)
	collect = func(p *packages.Package) {
		if p == nil {
			return
		}
		if _, ok := ld.nodes[p]; ok {
			return
		}
		isRoot := ld.roots[p]
		isStd := p.PkgPath == "unsafe" || goroot.FilesAreStd(p.PkgPath, p.CompiledGoFiles)
		deps := make([]string, 0, len(p.Imports))
		for k := range p.Imports {
			deps = append(deps, k)
		}
		slices.Sort(deps)
		ld.nodes[p] = &pkgNode{
			pkg: p,
			meta: &PkgMeta{
				IsRoot:   isRoot,
				IsStd:    isStd,
				DepOrder: deps,
			},
		}
		all = append(all, p)
		for _, k := range deps {
			collect(p.Imports[k])
		}
	}
	for _, p := range initial {
		collect(p)
	}

	// Load all initial packages (and transitively their dependencies) in parallel.
	var wg sync.WaitGroup
	for _, p := range initial {
		node := ld.nodes[p]
		wg.Go(func() {
			ld.load(node)
		})
	}
	wg.Wait()

	meta := make(map[*packages.Package]*PkgMeta, len(all))
	for _, p := range all {
		meta[p] = ld.nodes[p].meta
	}
	return &Result{
		Initial: initial,
		Fset:    ld.fset,
		Meta:    meta,
	}, nil
}

type pkgNode struct {
	pkg  *packages.Package
	meta *PkgMeta
	once sync.Once
}

type parseEntry struct {
	ready chan struct{}
	file  *ast.File
	err   error
}

type loader struct {
	opts       Options
	envID      string
	fset       *token.FileSet
	roots      map[*packages.Package]bool
	nodes      map[*packages.Package]*pkgNode
	parseMu    sync.Mutex
	parseCache map[string]*parseEntry
	cpuSem     chan struct{}
}

func (ld *loader) load(n *pkgNode) {
	n.once.Do(func() {
		ld.loadOnce(n)
	})
}

func (ld *loader) metaOf(p *packages.Package) *PkgMeta {
	if n := ld.nodes[p]; n != nil {
		return n.meta
	}
	return nil
}

func (ld *loader) loadOnce(n *pkgNode) {
	p := n.pkg
	p.Fset = ld.fset

	// First ensure all direct imports are loaded in parallel.
	if len(n.meta.DepOrder) > 0 {
		var wg sync.WaitGroup
		for _, path := range n.meta.DepOrder {
			dep := ld.nodes[p.Imports[path]]
			if dep != nil {
				wg.Go(func() {
					ld.load(dep)
				})
			}
		}
		wg.Wait()
	}

	if p.PkgPath == "unsafe" {
		p.Types = types.Unsafe
		n.meta.ExportOnly = true
		n.meta.SourceHash = "unsafe"
		n.meta.ExportKey = "unsafe"
		return
	}

	// Compute SourceHash and ExportKey. For non-root stdlib packages, use
	// fast file stat fingerprints (path+size+mtime) so warm/incremental runs
	// do not read ~30 MB of stdlib source files. For all other packages, hash
	// the file bytes directly (and keep them for parsing if needed).
	var fileBytes [][]byte
	if n.meta.IsStd && !n.meta.IsRoot {
		n.meta.SourceHash = hashStdFiles(p)
	} else {
		var hash string
		var snaps map[string]cache.WatchedFile
		hash, fileBytes, snaps = hashAndReadFiles(p)
		n.meta.SourceHash = hash
		n.meta.FileSnaps = snaps
	}
	n.meta.ExportKey = ld.computeExportKey(n)

	// Propagate IllTyped BEFORE deciding exportOnly so an ill-typed dependency
	// never leaves ExportOnly true.
	for _, path := range n.meta.DepOrder {
		if dep := p.Imports[path]; dep != nil && dep.IllTyped {
			p.IllTyped = true
		}
	}

	exportOnly := false
	if !p.IllTyped && len(p.Errors) == 0 && len(p.CompiledGoFiles) > 0 {
		if !n.meta.IsRoot && n.meta.IsStd {
			exportOnly = true
		} else if (!n.meta.IsRoot || ld.opts.AllowRootSkip) && ld.opts.SkipBody != nil && ld.opts.SkipBody(p, ld.metaOf) {
			exportOnly = true
		}
	}
	n.meta.ExportOnly = exportOnly

	if exportOnly {
		if ld.loadExportOnly(n, fileBytes) {
			return
		}
		// Fall through to full source load if export-only unexpectedly failed.
		n.meta.ExportOnly = false
	}

	ld.loadFull(n, fileBytes)
}

func (ld *loader) computeExportKey(n *pkgNode) string {
	p := n.pkg
	h := sha256.New()
	fmt.Fprintf(h, "%s\nenv=%s\npkg=%s\nname=%s\nsrc=%s\n",
		cache.SchemaVersion, ld.envID, p.PkgPath, p.Name, n.meta.SourceHash)
	for _, path := range n.meta.DepOrder {
		dep := ld.nodes[p.Imports[path]]
		if dep != nil {
			fmt.Fprintf(h, "dep:%s=%s\n", path, dep.meta.ExportKey)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// loadExportOnly populates p.Types without retaining AST syntax or TypesInfo.
// It tries the disk gcexportdata cache first; on miss it parses with stripped
// function bodies and IgnoreFuncBodies: true, then saves gcexportdata.
func (ld *loader) loadExportOnly(n *pkgNode, preRead [][]byte) bool {
	p := n.pkg

	if raw, ok := ld.opts.Store.Get(exportNamespace, n.meta.ExportKey); ok {
		impMap := collectCompleteImports(p)
		pkg, err := gcexportdata.Read(bytes.NewReader(raw), ld.fset, impMap, p.PkgPath)
		if err == nil && pkg != nil {
			setDirectImports(pkg, p, n.meta.DepOrder)
			p.Types = pkg
			p.Syntax = nil
			p.TypesInfo = nil
			return true
		}
	}

	// Cache miss: signature-only parse + type check (no comments, no bodies, no TypesInfo).
	ld.cpuSem <- struct{}{}
	files, errs := parseSignatureFiles(ld.fset, p.CompiledGoFiles, preRead)
	if len(errs) > 0 {
		<-ld.cpuSem
		return false
	}

	pkg := types.NewPackage(p.PkgPath, p.Name)
	var typeErr error
	tc := &types.Config{
		Importer:                 pkgImporter(p),
		IgnoreFuncBodies:         true,
		DisableUnusedImportCheck: true,
		FakeImportC:              true,
		Sizes:                    p.TypesSizes,
		GoVersion:                goVersionOf(p),
		Error: func(err error) {
			if typeErr == nil {
				typeErr = err
			}
		},
	}
	err := types.NewChecker(tc, ld.fset, pkg, nil).Files(files)
	<-ld.cpuSem
	if err != nil || typeErr != nil {
		return false
	}

	p.Types = pkg
	p.Syntax = nil
	p.TypesInfo = nil

	if ld.opts.Store.Enabled() {
		var buf bytes.Buffer
		if err := gcexportdata.Write(&buf, ld.fset, pkg); err == nil {
			ld.opts.Store.Put(exportNamespace, n.meta.ExportKey, buf.Bytes())
		}
	}
	return true
}

func (ld *loader) loadFull(n *pkgNode, preRead [][]byte) {
	p := n.pkg
	p.Types = types.NewPackage(p.PkgPath, p.Name)
	p.TypesInfo = &types.Info{
		Types:        make(map[ast.Expr]types.TypeAndValue),
		Defs:         make(map[*ast.Ident]types.Object),
		Uses:         make(map[*ast.Ident]types.Object),
		Implicits:    make(map[ast.Node]types.Object),
		Instances:    make(map[*ast.Ident]types.Instance),
		Scopes:       make(map[ast.Node]*types.Scope),
		Selections:   make(map[*ast.SelectorExpr]*types.Selection),
		FileVersions: make(map[*ast.File]string),
	}

	appendErr := func(err error) {
		switch e := err.(type) {
		case packages.Error:
			p.Errors = append(p.Errors, e)
		case *os.PathError:
			p.Errors = append(p.Errors, packages.Error{Pos: e.Path + ":1", Msg: e.Err.Error(), Kind: packages.ParseError})
		case scanner.ErrorList:
			for _, se := range e {
				p.Errors = append(p.Errors, packages.Error{Pos: se.Pos.String(), Msg: se.Msg, Kind: packages.ParseError})
			}
		case types.Error:
			p.TypeErrors = append(p.TypeErrors, e)
			p.Errors = append(p.Errors, packages.Error{Pos: e.Fset.Position(e.Pos).String(), Msg: e.Msg, Kind: packages.TypeError})
		default:
			p.Errors = append(p.Errors, packages.Error{Pos: "-", Msg: err.Error(), Kind: packages.UnknownError})
		}
	}

	files := make([]*ast.File, 0, len(p.CompiledGoFiles))
	hadParseErr := false
	for i, filename := range p.CompiledGoFiles {
		var src []byte
		if i < len(preRead) {
			src = preRead[i]
		}
		f, err := ld.parseFullCached(filename, src)
		if err != nil {
			hadParseErr = true
			appendErr(err)
		}
		if f != nil {
			files = append(files, f)
		}
	}
	p.Syntax = files

	tc := &types.Config{
		Importer:    pkgImporter(p),
		FakeImportC: true,
		Sizes:       p.TypesSizes,
		GoVersion:   goVersionOf(p),
		Error:       appendErr,
	}

	ld.cpuSem <- struct{}{}
	typErr := types.NewChecker(tc, ld.fset, p.Types, p.TypesInfo).Files(p.Syntax)
	<-ld.cpuSem

	if len(p.Errors) > 0 || hadParseErr || typErr != nil || len(p.TypeErrors) > 0 {
		p.IllTyped = true
	}

	if !p.IllTyped && len(p.Errors) == 0 && ld.opts.Store.Enabled() && !strings.HasSuffix(p.ID, ".test") {
		var buf bytes.Buffer
		if err := gcexportdata.Write(&buf, ld.fset, p.Types); err == nil {
			ld.opts.Store.Put(exportNamespace, n.meta.ExportKey, buf.Bytes())
		}
	}
}

func (ld *loader) parseFullCached(filename string, preRead []byte) (*ast.File, error) {
	ld.parseMu.Lock()
	e, ok := ld.parseCache[filename]
	if ok {
		ld.parseMu.Unlock()
		<-e.ready
		return e.file, e.err
	}
	e = &parseEntry{ready: make(chan struct{})}
	ld.parseCache[filename] = e
	ld.parseMu.Unlock()

	src := preRead
	var err error
	if src == nil {
		src, err = os.ReadFile(filename)
	}
	if err != nil {
		e.err = err
	} else {
		ld.cpuSem <- struct{}{}
		e.file, e.err = parser.ParseFile(ld.fset, filename, src, parser.AllErrors|parser.ParseComments|parser.SkipObjectResolution)
		<-ld.cpuSem
	}
	close(e.ready)
	return e.file, e.err
}

func parseSignatureFiles(fset *token.FileSet, filenames []string, preRead [][]byte) ([]*ast.File, []error) {
	files := make([]*ast.File, 0, len(filenames))
	var errs []error
	for i, filename := range filenames {
		var src []byte
		var err error
		if i < len(preRead) && preRead[i] != nil {
			src = preRead[i]
		} else {
			src, err = os.ReadFile(filename)
			if err != nil {
				errs = append(errs, err)
				continue
			}
		}
		f, err := parser.ParseFile(fset, filename, src, parser.SkipObjectResolution)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// Clear function body statements immediately so GC can reclaim them
		// while preserving a non-nil BlockStmt for generic functions (which
		// go/types requires to have a body even with IgnoreFuncBodies: true).
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				fd.Body.List = nil
			}
		}
		files = append(files, f)
	}
	return files, errs
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

func pkgImporter(p *packages.Package) types.Importer {
	return importerFunc(func(path string) (*types.Package, error) {
		if path == "unsafe" {
			return types.Unsafe, nil
		}
		imp := p.Imports[path]
		if imp == nil {
			return nil, fmt.Errorf("no metadata for %s", path)
		}
		if imp.Types != nil {
			return imp.Types, nil
		}
		return nil, fmt.Errorf("missing types for %s", path)
	})
}

// collectCompleteImports builds a fresh, goroutine-local map of every
// transitively imported *types.Package reachable from p's direct imports.
func collectCompleteImports(p *packages.Package) map[string]*types.Package {
	out := map[string]*types.Package{
		"unsafe": types.Unsafe,
	}
	seen := map[*packages.Package]bool{}
	var walk func(cur *packages.Package)
	walk = func(cur *packages.Package) {
		if cur == nil || seen[cur] {
			return
		}
		seen[cur] = true
		if cur.Types != nil && cur.Types.Complete() {
			out[cur.PkgPath] = cur.Types
		}
		for _, imp := range cur.Imports {
			walk(imp)
		}
	}
	for _, imp := range p.Imports {
		walk(imp)
	}
	return out
}

func setDirectImports(pkg *types.Package, p *packages.Package, depOrder []string) {
	imps := make([]*types.Package, 0, len(depOrder))
	seen := map[*types.Package]bool{}
	for _, path := range depOrder {
		if dep := p.Imports[path]; dep != nil && dep.Types != nil && !seen[dep.Types] {
			seen[dep.Types] = true
			imps = append(imps, dep.Types)
		}
	}
	pkg.SetImports(imps)
}

func goVersionOf(p *packages.Package) string {
	if p.Module != nil && p.Module.GoVersion != "" {
		return "go" + p.Module.GoVersion
	}
	return ""
}

func hashStdFiles(p *packages.Package) string {
	h := sha256.New()
	fmt.Fprintf(h, "std:%s:%s\n", p.PkgPath, goVersionOf(p))
	for _, f := range p.CompiledGoFiles {
		fi, err := os.Stat(f)
		if err != nil {
			fmt.Fprintf(h, "missing:%s\n", f)
			continue
		}
		fmt.Fprintf(h, "%s:%d:%d\n", f, fi.Size(), fi.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil))
}

func hashAndReadFiles(p *packages.Package) (string, [][]byte, map[string]cache.WatchedFile) {
	h := sha256.New()
	fmt.Fprintf(h, "pkg:%s:%s:%s:%s\n", p.ID, p.PkgPath, p.ForTest, goVersionOf(p))
	data := make([][]byte, len(p.CompiledGoFiles))
	snaps := make(map[string]cache.WatchedFile, len(p.CompiledGoFiles))
	for i, f := range p.CompiledGoFiles {
		fi, statErr := os.Stat(f)
		b, err := os.ReadFile(f)
		if err != nil {
			fmt.Fprintf(h, "err:%s:%v\n", f, err)
			continue
		}
		data[i] = b
		sum := sha256.Sum256(b)
		hexSum := hex.EncodeToString(sum[:])
		fmt.Fprintf(h, "%s:%s\n", f, hexSum)
		if statErr == nil && !fi.IsDir() {
			snaps[f] = cache.WatchedFile{
				Path:    f,
				Size:    int64(len(b)),
				MtimeNs: fi.ModTime().UnixNano(),
				SHA256:  hexSum,
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)), data, snaps
}

// ReloadFull parses and type-checks p from source with full Syntax and
// TypesInfo, using p's already-loaded direct imports. It is a safety-net
// fallback when a cached export-only package encounters an unreadable or
// mismatched action cache entry during analysis.
func ReloadFull(p *packages.Package) error {
	if p == nil {
		return fmt.Errorf("nil package")
	}
	if p.Fset == nil {
		p.Fset = token.NewFileSet()
	}
	files := make([]*ast.File, 0, len(p.CompiledGoFiles))
	for _, filename := range p.CompiledGoFiles {
		src, err := os.ReadFile(filename)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(p.Fset, filename, src, parser.AllErrors|parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files = append(files, f)
	}
	info := &types.Info{
		Types:        make(map[ast.Expr]types.TypeAndValue),
		Defs:         make(map[*ast.Ident]types.Object),
		Uses:         make(map[*ast.Ident]types.Object),
		Implicits:    make(map[ast.Node]types.Object),
		Instances:    make(map[*ast.Ident]types.Instance),
		Scopes:       make(map[ast.Node]*types.Scope),
		Selections:   make(map[*ast.SelectorExpr]*types.Selection),
		FileVersions: make(map[*ast.File]string),
	}
	pkg := types.NewPackage(p.PkgPath, p.Name)
	var firstErr error
	tc := &types.Config{
		Importer:    pkgImporter(p),
		FakeImportC: true,
		Sizes:       p.TypesSizes,
		GoVersion:   goVersionOf(p),
		Error: func(err error) {
			if firstErr == nil {
				firstErr = err
			}
		},
	}
	if err := types.NewChecker(tc, p.Fset, pkg, info).Files(files); err != nil {
		return err
	}
	if firstErr != nil {
		return firstErr
	}
	p.Types = pkg
	p.Syntax = files
	p.TypesInfo = info
	return nil
}

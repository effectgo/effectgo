// Package fastcheck executes go/analysis analyzers over a fastload package
// graph with per-package content-addressed disk caching of exported facts,
// diagnostics, and hidden-duplicate keys.
package fastcheck

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/packages"

	"github.com/effectgo/effectgo/errset"
	"github.com/effectgo/effectgo/internal/cache"
	"github.com/effectgo/effectgo/internal/fastload"
	"github.com/effectgo/effectgo/internal/hidden"
	"github.com/effectgo/effectgo/internal/stubs"
)

const actionNamespace = "actions-v1"

// Options configures a fastcheck run.
type Options struct {
	Store       *cache.Store
	ToolID      string
	EnvID       string
	NeedResults bool // true when callers read Action.Result (e.g. tsgen, openapi, http)
	Sequential  bool
}

// Planner coordinates cache key computation between fastload (which decides
// whether a package can skip body parsing) and Analyze (which executes or
// replays each action).
type Planner struct {
	analyzers        []*analysis.Analyzer
	rootAnalyzers    []*analysis.Analyzer // transitive closure of analyzers + Requires for roots
	nonRootAnalyzers []*analysis.Analyzer // analyzers (and their Requires) that run on non-root deps
	opts             Options
	toolID           string
	envID            string
	flagKeys         map[*analysis.Analyzer]string

	keyMu      sync.Mutex
	actionKeys map[actionKeyID]string
	preloadMu  sync.Mutex
	preloaded  map[actionKeyID]*cachedAction
	stubDigMu  sync.Mutex
	stubDigs   map[string]string // dir -> stub digest
}

type actionKeyID struct {
	a *analysis.Analyzer
	p *packages.Package
}

// NewPlanner constructs a Planner for analyzers and opts.
func NewPlanner(analyzers []*analysis.Analyzer, opts Options) (*Planner, error) {
	if err := analysis.Validate(analyzers); err != nil {
		return nil, err
	}
	toolID := opts.ToolID
	if toolID == "" {
		toolID = cache.ToolID(opts.Store)
	}
	envID := opts.EnvID
	if envID == "" {
		envID = cache.EnvID()
	}

	// Collect transitive closure of required analyzers, precompute flag keys,
	// and compute the exact sets of analyzers that execute on root vs non-root
	// packages (mirroring Analyze's mkAction graph construction).
	flagKeys := map[*analysis.Analyzer]string{}
	var rootAnalyzers []*analysis.Analyzer
	seenRoot := map[*analysis.Analyzer]bool{}
	var collectRoot func(a *analysis.Analyzer)
	collectRoot = func(a *analysis.Analyzer) {
		if seenRoot[a] {
			return
		}
		seenRoot[a] = true
		flagKeys[a] = analyzerFlagKey(a)
		for _, req := range a.Requires {
			collectRoot(req)
		}
		rootAnalyzers = append(rootAnalyzers, a)
	}
	for _, a := range analyzers {
		collectRoot(a)
	}

	// An analyzer runs on non-root dependencies iff it has FactTypes (reached
	// from any root analyzer or its Requires) OR is horizontally Required by
	// one that runs on non-root dependencies.
	var nonRootAnalyzers []*analysis.Analyzer
	seenNonRoot := map[*analysis.Analyzer]bool{}
	var collectNonRoot func(a *analysis.Analyzer)
	collectNonRoot = func(a *analysis.Analyzer) {
		if seenNonRoot[a] {
			return
		}
		seenNonRoot[a] = true
		for _, req := range a.Requires {
			collectNonRoot(req)
		}
		nonRootAnalyzers = append(nonRootAnalyzers, a)
	}
	for _, a := range rootAnalyzers {
		if len(a.FactTypes) > 0 {
			collectNonRoot(a)
		}
	}

	return &Planner{
		analyzers:        analyzers,
		rootAnalyzers:    rootAnalyzers,
		nonRootAnalyzers: nonRootAnalyzers,
		opts:             opts,
		toolID:           toolID,
		envID:            envID,
		flagKeys:         flagKeys,
		actionKeys:       map[actionKeyID]string{},
		preloaded:        map[actionKeyID]*cachedAction{},
		stubDigs:         map[string]string{},
	}, nil
}

func analyzerFlagKey(a *analysis.Analyzer) string {
	var parts []string
	a.Flags.VisitAll(func(f *flag.Flag) {
		parts = append(parts, f.Name+"="+f.Value.String())
	})
	slices.Sort(parts)
	if a.Name == "errset" {
		parts = append(parts, fmt.Sprintf("buildFlows=%v", errset.BuildFlows()))
	}
	return strings.Join(parts, "\n")
}

// SkipBody reports whether package p can be loaded without AST bodies and
// TypesInfo because every analyzer that needs to run on p already has a valid,
// decodable disk cache entry. Valid entries are preloaded in memory so
// execOnce does not re-read them or race with concurrent cache eviction.
func (pl *Planner) SkipBody(p *packages.Package, metaOf func(*packages.Package) *fastload.PkgMeta) bool {
	if !pl.opts.Store.Enabled() || p == nil || p.IllTyped || len(p.Errors) > 0 {
		return false
	}
	meta := metaOf(p)
	if meta == nil || (meta.IsRoot && pl.opts.NeedResults) {
		return false
	}
	needed := pl.nonRootAnalyzers
	if meta.IsRoot {
		needed = pl.rootAnalyzers
	}
	loaded := make(map[actionKeyID]*cachedAction, len(needed))
	for _, a := range needed {
		key, ok := pl.actionKey(a, p, metaOf)
		if !ok {
			return false
		}
		raw, ok := pl.opts.Store.Get(actionNamespace, key)
		if !ok {
			return false
		}
		ca, err := unmarshalActionCache(a, raw)
		if err != nil {
			return false
		}
		loaded[actionKeyID{a: a, p: p}] = ca
	}
	pl.preloadMu.Lock()
	for id, ca := range loaded {
		pl.preloaded[id] = ca
	}
	pl.preloadMu.Unlock()
	return true
}

func (pl *Planner) takePreloaded(a *analysis.Analyzer, p *packages.Package) *cachedAction {
	id := actionKeyID{a: a, p: p}
	pl.preloadMu.Lock()
	ca := pl.preloaded[id]
	delete(pl.preloaded, id)
	pl.preloadMu.Unlock()
	return ca
}

func (pl *Planner) stubDigestForPkg(p *packages.Package) (string, bool) {
	dir := "."
	// Prefer GoFiles over CompiledGoFiles: for cgo packages, CompiledGoFiles
	// may point into GOCACHE rather than the module directory where
	// effectgo.stubs lives.
	if len(p.GoFiles) > 0 {
		dir = filepath.Dir(p.GoFiles[0])
	} else if len(p.CompiledGoFiles) > 0 {
		dir = filepath.Dir(p.CompiledGoFiles[0])
	}
	pl.stubDigMu.Lock()
	if d, ok := pl.stubDigs[dir]; ok {
		pl.stubDigMu.Unlock()
		return d, true
	}
	pl.stubDigMu.Unlock()

	_, digest, err := stubs.RulesAndDigestFor(dir)
	if err != nil {
		return "", false
	}
	pl.stubDigMu.Lock()
	pl.stubDigs[dir] = digest
	pl.stubDigMu.Unlock()
	return digest, true
}

func (pl *Planner) actionKey(
	a *analysis.Analyzer,
	p *packages.Package,
	metaOf func(*packages.Package) *fastload.PkgMeta,
) (string, bool) {
	id := actionKeyID{a: a, p: p}
	pl.keyMu.Lock()
	if k, ok := pl.actionKeys[id]; ok {
		pl.keyMu.Unlock()
		return k, true
	}
	pl.keyMu.Unlock()

	meta := metaOf(p)
	if meta == nil {
		return "", false
	}
	stubDig, ok := pl.stubDigestForPkg(p)
	if !ok {
		return "", false
	}

	h := sha256.New()
	modPath := ""
	if p.Module != nil {
		modPath = p.Module.Path
	}
	stdNonRoot := !meta.IsRoot && meta.IsStd
	fmt.Fprintf(h, "%s\ntool=%s\nenv=%s\nanalyzer=%s\nflags=%s\nstubs=%s\nid=%s\npkg=%s\nname=%s\nfortest=%s\nmod=%s\nsrc=%s\nstdnr=%v\n",
		cache.SchemaVersion, pl.toolID, pl.envID, a.Name, pl.flagKeys[a], stubDig,
		p.ID, p.PkgPath, p.Name, p.ForTest, modPath, meta.SourceHash, stdNonRoot)

	for _, req := range a.Requires {
		rk, ok := pl.actionKey(req, p, metaOf)
		if !ok {
			return "", false
		}
		fmt.Fprintf(h, "req:%s=%s\n", req.Name, rk)
	}
	if len(a.FactTypes) > 0 {
		for _, impPath := range meta.DepOrder {
			imp := p.Imports[impPath]
			if imp == nil {
				continue
			}
			dk, ok := pl.actionKey(a, imp, metaOf)
			if !ok {
				return "", false
			}
			fmt.Fprintf(h, "dep:%s=%s\n", impPath, dk)
		}
	}

	key := hex.EncodeToString(h.Sum(nil))
	pl.keyMu.Lock()
	pl.actionKeys[id] = key
	pl.keyMu.Unlock()
	return key, true
}

// Graph holds the completed action graph.
type Graph struct {
	Roots []*Action
}

func (g *Graph) forEach(fn func(*Action)) {
	seen := make(map[*Action]bool)
	var visit func(*Action)
	visit = func(act *Action) {
		if seen[act] {
			return
		}
		seen[act] = true
		for _, dep := range act.Deps {
			visit(dep)
		}
		fn(act)
	}
	for _, root := range g.Roots {
		visit(root)
	}
}

// Action represents one (Analyzer, Package) execution in the graph.
type Action struct {
	Analyzer    *analysis.Analyzer
	Package     *packages.Package
	IsRoot      bool
	Deps        []*Action
	Result      any
	Err         error
	Diagnostics []ResolvedDiag
	CacheHit    bool

	pl           *Planner
	allMeta      map[*packages.Package]*fastload.PkgMeta
	once         sync.Once
	objectFacts  map[objectFactKey]analysis.Fact
	packageFacts map[packageFactKey]analysis.Fact
}

func (act *Action) String() string {
	return fmt.Sprintf("%s@%s", act.Analyzer.Name, act.Package.ID)
}

type objectFactKey struct {
	obj types.Object
	typ reflect.Type
}

type packageFactKey struct {
	pkg *types.Package
	typ reflect.Type
}

// Analyze executes (or replays from cache) all analyzers over roots.
func (pl *Planner) Analyze(roots []*packages.Package, meta map[*packages.Package]*fastload.PkgMeta) (*Graph, error) {
	type key struct {
		a *analysis.Analyzer
		p *packages.Package
	}
	actions := make(map[key]*Action)

	var mkAction func(a *analysis.Analyzer, p *packages.Package) *Action
	mkAction = func(a *analysis.Analyzer, p *packages.Package) *Action {
		k := key{a, p}
		if act, ok := actions[k]; ok {
			return act
		}
		act := &Action{
			Analyzer: a,
			Package:  p,
			pl:       pl,
			allMeta:  meta,
		}
		for _, req := range a.Requires {
			act.Deps = append(act.Deps, mkAction(req, p))
		}
		if len(a.FactTypes) > 0 {
			paths := make([]string, 0, len(p.Imports))
			for path := range p.Imports {
				paths = append(paths, path)
			}
			slices.Sort(paths)
			for _, path := range paths {
				act.Deps = append(act.Deps, mkAction(a, p.Imports[path]))
			}
		}
		actions[k] = act
		return act
	}

	var rootActs []*Action
	for _, a := range pl.analyzers {
		for _, p := range roots {
			act := mkAction(a, p)
			act.IsRoot = true
			rootActs = append(rootActs, act)
		}
	}

	execAll(rootActs, pl.opts.Sequential)

	for _, act := range actions {
		if !act.IsRoot {
			act.Result = nil
		}
	}
	return &Graph{Roots: rootActs}, nil
}

func execAll(acts []*Action, sequential bool) {
	if sequential {
		for _, act := range acts {
			act.exec()
		}
		return
	}
	var wg sync.WaitGroup
	for _, act := range acts {
		wg.Go(func() {
			act.exec()
		})
	}
	wg.Wait()
}

func (act *Action) exec() {
	act.once.Do(act.execOnce)
}

func (act *Action) execOnce() {
	execAll(act.Deps, act.pl.opts.Sequential)

	var failed []string
	for _, dep := range act.Deps {
		if dep.Err != nil {
			failed = append(failed, dep.String())
		}
	}
	if len(failed) > 0 {
		slices.Sort(failed)
		act.Err = fmt.Errorf("failed prerequisites: %s", strings.Join(failed, ", "))
		return
	}

	inputs := make(map[*analysis.Analyzer]any)
	act.objectFacts = make(map[objectFactKey]analysis.Fact)
	act.packageFacts = make(map[packageFactKey]analysis.Fact)
	for _, dep := range act.Deps {
		if dep.Package == act.Package {
			inputs[dep.Analyzer] = dep.Result
		} else if dep.Analyzer == act.Analyzer {
			inheritFacts(act, dep)
		}
	}

	p := act.Package
	meta := act.allMeta[p]
	isNonRootStd := meta != nil && meta.IsStd && !meta.IsRoot
	canUseCache := act.pl.opts.Store.Enabled() && !p.IllTyped && len(p.Errors) == 0 && !(act.IsRoot && act.pl.opts.NeedResults)
	// Do not skip an analyzer with ResultType on non-root stdlib packages
	// (their Run is a ~100ns fast-path that returns a typed empty Result for
	// horizontal dependents like adapters/gin and adapters/huma). On non-stdlib
	// packages, a ResultType analyzer may only skip when p was loaded
	// export-only (meaning all analyzers on p hit cache).
	if act.Analyzer.ResultType != nil {
		if isNonRootStd || meta == nil || !meta.ExportOnly {
			canUseCache = false
		}
	}

	var cacheKey string
	if act.pl.opts.Store.Enabled() && !p.IllTyped && len(p.Errors) == 0 && !(isNonRootStd && act.Analyzer.ResultType != nil) {
		cacheKey, _ = act.pl.actionKey(act.Analyzer, p, func(pkg *packages.Package) *fastload.PkgMeta {
			return act.allMeta[pkg]
		})
	}

	var hydrateErr error
	if canUseCache && cacheKey != "" {
		ca := act.pl.takePreloaded(act.Analyzer, p)
		if ca == nil {
			if raw, ok := act.pl.opts.Store.Get(actionNamespace, cacheKey); ok {
				ca, _ = unmarshalActionCache(act.Analyzer, raw)
			}
		}
		if ca != nil {
			objF, pkgF, diags, hiddenKeys, err := hydrateActionCache(act.Analyzer, p.Types, ca)
			if err == nil {
				for k, v := range objF {
					act.objectFacts[k] = v
				}
				for k, v := range pkgF {
					act.packageFacts[k] = v
				}
				act.Diagnostics = diags
				if len(hiddenKeys) > 0 {
					hidden.AddAll(act.Analyzer.Name, p.Types, hiddenKeys)
				}
				act.CacheHit = true
				return
			}
			hydrateErr = err
		}
	}

	// Safety guard: never execute an analyzer on a non-stdlib package whose
	// Syntax/TypesInfo was skipped for caching (it would produce false-clean
	// zero diagnostics and poison the cache).
	if meta != nil && meta.ExportOnly && !meta.IsStd {
		act.Err = fmt.Errorf("cached action unavailable for export-only package %s (canUseCache=%v key=%v err=%v)", p.ID, canUseCache, cacheKey != "", hydrateErr)
		return
	}

	if p.IllTyped && !act.Analyzer.RunDespiteErrors {
		act.Err = fmt.Errorf("analysis skipped due to errors in package")
		return
	}

	module := &analysis.Module{}
	if p.Module != nil {
		module = &analysis.Module{
			Path:      p.Module.Path,
			Version:   p.Module.Version,
			Replace:   nil,
			Main:      p.Module.Main,
			Indirect:  p.Module.Indirect,
			Dir:       p.Module.Dir,
			GoMod:     p.Module.GoMod,
			GoVersion: p.Module.GoVersion,
		}
	}

	pass := &analysis.Pass{
		Analyzer:     act.Analyzer,
		Fset:         p.Fset,
		Files:        p.Syntax,
		OtherFiles:   p.OtherFiles,
		IgnoredFiles: p.IgnoredFiles,
		Pkg:          p.Types,
		TypesInfo:    p.TypesInfo,
		TypesSizes:   p.TypesSizes,
		TypeErrors:   p.TypeErrors,
		Module:       module,
		ResultOf:     inputs,
		ReadFile:     os.ReadFile,
		Report: func(d analysis.Diagnostic) {
			act.Diagnostics = append(act.Diagnostics, resolveDiag(p.Fset, act.Analyzer, d))
		},
		ImportObjectFact:  act.importObjectFact,
		ExportObjectFact:  act.exportObjectFact,
		ImportPackageFact: act.importPackageFact,
		ExportPackageFact: act.exportPackageFact,
		AllObjectFacts:    act.allObjectFacts,
		AllPackageFacts:   act.allPackageFacts,
	}

	res, err := act.Analyzer.Run(pass)
	pass.ExportObjectFact = nil
	pass.ExportPackageFact = nil
	if err != nil {
		act.Err = err
		return
	}
	if got, want := reflect.TypeOf(res), act.Analyzer.ResultType; got != want {
		act.Err = fmt.Errorf("internal error: on package %s, analyzer %s returned a result of type %v, but declared ResultType %v",
			p.PkgPath, act.Analyzer, got, want)
		return
	}
	act.Result = res

	if cacheKey != "" && act.pl.opts.Store.Enabled() && !p.IllTyped && len(p.Errors) == 0 {
		hKeys := hidden.Keys(act.Analyzer.Name, p.Types)
		if raw, err := encodeActionCache(act.Analyzer, p.Types, act.objectFacts, act.packageFacts, act.Diagnostics, hKeys); err == nil {
			act.pl.opts.Store.Put(actionNamespace, cacheKey, raw)
		}
	}
}

func inheritFacts(act, dep *Action) {
	for k, fact := range dep.objectFacts {
		if !exportedFrom(k.obj, dep.Package.Types) {
			continue
		}
		act.objectFacts[k] = fact
	}
	for k, fact := range dep.packageFacts {
		act.packageFacts[k] = fact
	}
}

func exportedFrom(obj types.Object, pkg *types.Package) bool {
	switch obj := obj.(type) {
	case *types.Func:
		return obj.Exported() && obj.Pkg() == pkg || obj.Signature().Recv() != nil
	case *types.Var:
		if obj.IsField() {
			return true
		}
		return obj.Pkg() == pkg
	case *types.TypeName, *types.Const:
		return true
	}
	return false
}

func (act *Action) importObjectFact(obj types.Object, ptr analysis.Fact) bool {
	if obj == nil {
		panic("nil object")
	}
	k := objectFactKey{obj: obj, typ: reflect.TypeOf(ptr)}
	if v, ok := act.objectFacts[k]; ok {
		reflect.ValueOf(ptr).Elem().Set(reflect.ValueOf(v).Elem())
		return true
	}
	return false
}

func (act *Action) exportObjectFact(obj types.Object, fact analysis.Fact) {
	if obj.Pkg() != act.Package.Types {
		panic(fmt.Sprintf("internal error: in analysis %s of %s: cannot export fact on object of %v", act.Analyzer, act.Package, obj.Pkg()))
	}
	k := objectFactKey{obj: obj, typ: reflect.TypeOf(fact)}
	act.objectFacts[k] = fact
}

func (act *Action) allObjectFacts() []analysis.ObjectFact {
	out := make([]analysis.ObjectFact, 0, len(act.objectFacts))
	for k, fact := range act.objectFacts {
		out = append(out, analysis.ObjectFact{Object: k.obj, Fact: fact})
	}
	return out
}

func (act *Action) importPackageFact(pkg *types.Package, ptr analysis.Fact) bool {
	if pkg == nil {
		panic("nil package")
	}
	k := packageFactKey{pkg: pkg, typ: reflect.TypeOf(ptr)}
	if v, ok := act.packageFacts[k]; ok {
		reflect.ValueOf(ptr).Elem().Set(reflect.ValueOf(v).Elem())
		return true
	}
	return false
}

func (act *Action) exportPackageFact(fact analysis.Fact) {
	k := packageFactKey{pkg: act.Package.Types, typ: reflect.TypeOf(fact)}
	act.packageFacts[k] = fact
}

func (act *Action) allPackageFacts() []analysis.PackageFact {
	out := make([]analysis.PackageFact, 0, len(act.packageFacts))
	for k, fact := range act.packageFacts {
		out = append(out, analysis.PackageFact{Package: k.pkg, Fact: fact})
	}
	return out
}

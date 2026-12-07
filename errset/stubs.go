package errset

// Error stubs. The file format is shared with the effects analyzer and is
// parsed by internal/stubs. This analyzer consumes the "errors" rules; the
// "effects" rules belong to effects and are ignored here.
//
// An errors rule names a function or method and lists its error variants:
//
//	errors <target> <variant,variant,...>   (or: none)
//
// Variants are fully qualified: pkgpath.Name (sentinel), type:pkgpath.Type,
// iface:pkgpath.Iface, or ?. Stubs take precedence over contracts and inference.
//
// A variant whose package is in the import graph of the analyzed package is
// resolved against the type information: a missing name or a kind mismatch is
// a hard error. A variant whose package is not in the import graph is kept as
// its qualified string and matched by string identity; its method set is then
// unknown, so iface: coverage can only match by key.

import (
	"fmt"
	"go/ast"
	"go/types"
	"strconv"
	"strings"
	"sync"

	"github.com/effectgo/effectgo/internal/stubs"
)

// stubToken is one parsed variant of an errors rule.
type stubToken struct {
	kind     string // KindOpaque, KindSentinel, KindType or KindIface
	qual     string // pkgpath.Name, empty for opaque
	pkg, sym string // split of qual
}

// stubRule is one errors rule with its variants parsed.
type stubRule struct {
	file   string
	line   int
	target stubs.Target
	none   bool
	tokens []stubToken
}

func parseVariant(tok string) (stubToken, error) {
	switch {
	case tok == "?":
		return stubToken{kind: KindOpaque}, nil
	case tok == "none":
		return stubToken{}, fmt.Errorf("none must be the whole variant list")
	case strings.HasPrefix(tok, "param:"):
		return stubToken{}, fmt.Errorf("%s: param: variants are not allowed in stub files", tok)
	}
	kind, qual := KindSentinel, tok
	switch {
	case strings.HasPrefix(tok, "type:"):
		kind, qual = KindType, strings.TrimPrefix(tok, "type:")
	case strings.HasPrefix(tok, ifacePrefix):
		kind, qual = KindIface, strings.TrimPrefix(tok, ifacePrefix)
	}
	pkg, sym, err := stubs.SplitQual(qual)
	if err != nil {
		return stubToken{}, fmt.Errorf("variant %v (must be pkgpath.Name, type:pkgpath.Type, iface:pkgpath.Iface or ?)", err)
	}
	return stubToken{kind: kind, qual: qual, pkg: pkg, sym: sym}, nil
}

// parseErrorRules turns the errors rules of a parsed stub file into stubRules.
func parseErrorRules(rules []stubs.Rule) ([]stubRule, error) {
	var out []stubRule
	for _, r := range rules {
		if r.Verb != stubs.VerbErrors {
			continue
		}
		sr := stubRule{file: r.File, line: r.Line, target: r.Target}
		if r.Value == "none" {
			sr.none = true
		} else {
			for _, tok := range strings.Split(r.Value, ",") {
				v, err := parseVariant(tok)
				if err != nil {
					return nil, fmt.Errorf("%s:%d: %v", r.File, r.Line, err)
				}
				sr.tokens = append(sr.tokens, v)
			}
		}
		out = append(out, sr)
	}
	return out, nil
}

// parseStubFile parses one stub file and returns its errors rules.
func parseStubFile(path string) ([]stubRule, error) {
	rules, err := stubs.ParseFile(path)
	if err != nil {
		return nil, err
	}
	return parseErrorRules(rules)
}

// compiledErrStubs holds the package-independent parsed stub data shared across
// packages that see the same stub digest. All fields are read-only once built.
type compiledErrStubs struct {
	errRules    []stubRule
	statusRules []statusRule
	statusFuncs map[string]stubs.StatusValue
	routeRules  map[string]RouteRule
	// defaultSets holds the prebuilt identity-variant errSet for each errRule
	// index when none of its tokens resolve against the package's import graph.
	defaultSets []errSet
	defaultKeys []string
}

type errStubCacheEntry struct {
	data *compiledErrStubs
	err  error
}

var errStubCache sync.Map // stub digest -> errStubCacheEntry

func compileErrStubs(rules []stubs.Rule) (*compiledErrStubs, error) {
	errRules, err := parseErrorRules(rules)
	if err != nil {
		return nil, err
	}
	statusFuncs := map[string]stubs.StatusValue{}
	var statusRules []statusRule
	for _, r := range rules {
		if r.Verb != stubs.VerbStatus {
			continue
		}
		if r.Target.Name == "" {
			code, _ := strconv.Atoi(r.Value)
			statusRules = append(statusRules, statusRule{pkg: r.Target.Pkg, typ: r.Target.Type, code: code})
			continue
		}
		v, err := stubs.ParseStatusValue(r.Value)
		if err != nil {
			continue
		}
		statusFuncs[r.Target.Pkg+"."+r.Target.Name] = v
	}
	defaultSets := make([]errSet, len(errRules))
	defaultKeys := make([]string, len(errRules))
	for i, r := range errRules {
		set := errSet{}
		if !r.none {
			for _, t := range r.tokens {
				if t.kind == KindOpaque {
					set.put(opaqueVariant())
				} else {
					set.put(identityVariant(t))
				}
			}
		}
		defaultSets[i] = set
		t := r.target
		switch {
		case t.TypeOnly:
			defaultKeys[i] = t.Pkg + "." + t.Type
		case !t.Method:
			defaultKeys[i] = t.Pkg + "." + t.Name
		case t.Pkg == "":
			defaultKeys[i] = t.Type + "." + t.Name
		default:
			defaultKeys[i] = t.Pkg + "." + t.Type + "." + t.Name
		}
	}
	return &compiledErrStubs{
		errRules:    errRules,
		statusRules: statusRules,
		statusFuncs: statusFuncs,
		routeRules:  RouteRules(rules),
		defaultSets: defaultSets,
		defaultKeys: defaultKeys,
	}, nil
}

// loadStubs parses the stub files of this package (see stubs.RulesForPass) and
// resolves them against this package's import graph.
func (p *pkgState) loadStubs() error {
	rules, digest, err := stubs.RulesAndDigestForPass(p.pass)
	if err != nil {
		return err
	}
	var cs *compiledErrStubs
	if v, ok := errStubCache.Load(digest); ok {
		e := v.(errStubCacheEntry)
		if e.err != nil {
			return e.err
		}
		cs = e.data
	} else {
		cs, err = compileErrStubs(rules)
		errStubCache.Store(digest, errStubCacheEntry{data: cs, err: err})
		if err != nil {
			return err
		}
	}
	p.statusFuncs = cs.statusFuncs
	p.routeRules = cs.routeRules
	p.loadStatusStubs(cs.statusRules)
	p.stubs = make(map[string]errSet, len(cs.errRules))
	for i, r := range cs.errRules {
		key := cs.defaultKeys[i]
		if r.target.Method && r.target.Pkg != "" && p.findPkg(r.target.Pkg) != nil {
			key = p.targetKeyOf(r.target)
		}
		needsResolve := false
		if !r.none {
			for _, t := range r.tokens {
				if t.kind != KindOpaque && p.findPkg(t.pkg) != nil {
					needsResolve = true
					break
				}
			}
		}
		if !needsResolve {
			p.stubs[key] = cs.defaultSets[i]
			continue
		}
		set := errSet{}
		for _, t := range r.tokens {
			v, err := p.stubVariant(t)
			if err != nil {
				return fmt.Errorf("%s:%d: %w", r.file, r.line, err)
			}
			set.put(v)
		}
		p.stubs[key] = set
	}
	return nil
}

// targetKeyOf is the key under which a stub rule is stored. It matches
// targetKey of the function it names; pointer receivers share the key of the
// value receiver, as targetKey does.
func (p *pkgState) targetKeyOf(t stubs.Target) string {
	if t.TypeOnly {
		return t.Pkg + "." + t.Type // a named func type: the key of its type name
	}
	if !t.Method {
		return t.Pkg + "." + t.Name
	}
	if t.Pkg == "" {
		return t.Type + "." + t.Name // predeclared (error).M
	}
	pkg, typ := p.canonicalType(t.Pkg, t.Type)
	return pkg + "." + typ + "." + t.Name
}

// canonicalType follows a type alias (for example fuego.ContextWithBody) to
// the origin named type, when the package is in the import graph.
func (p *pkgState) canonicalType(pkgPath, name string) (string, string) {
	pkg := p.findPkg(pkgPath)
	if pkg == nil {
		return pkgPath, name
	}
	tn, ok := pkg.Scope().Lookup(name).(*types.TypeName)
	if !ok || !tn.IsAlias() {
		return pkgPath, name
	}
	if n, ok := types.Unalias(tn.Type()).(*types.Named); ok {
		o := n.Origin().Obj()
		if o.Pkg() != nil {
			return o.Pkg().Path(), o.Name()
		}
	}
	return pkgPath, name
}

// findPkg returns the package with the given path from the transitive import
// graph of the analyzed package, or nil.
func (p *pkgState) findPkg(path string) *types.Package {
	if path == p.pass.Pkg.Path() {
		return p.pass.Pkg
	}
	if p.pkgIndex == nil {
		p.pkgIndex = map[string]*types.Package{}
		var walk func(*types.Package)
		walk = func(pkg *types.Package) {
			for _, imp := range pkg.Imports() {
				if _, seen := p.pkgIndex[imp.Path()]; seen {
					continue
				}
				p.pkgIndex[imp.Path()] = imp
				walk(imp)
			}
		}
		walk(p.pass.Pkg)
	}
	return p.pkgIndex[path]
}

// stubVariant resolves one variant of a stub rule.
//
// The package scope of an imported package is partial: export data holds only
// the objects that the analyzed package's dependencies reference. So a name
// missing from an imported package is not an error; the variant falls back to
// string identity. A missing name in the analyzed package itself is an error.
func (p *pkgState) stubVariant(t stubToken) (Variant, error) {
	if t.kind == KindOpaque {
		return opaqueVariant(), nil
	}
	pkg := p.findPkg(t.pkg)
	if pkg == nil {
		return identityVariant(t), nil
	}
	obj := pkg.Scope().Lookup(t.sym)
	if obj == nil {
		if pkg == p.pass.Pkg {
			return Variant{}, fmt.Errorf("%s: no such name in this package", t.qual)
		}
		return identityVariant(t), nil
	}
	v, ok := p.variantFromObject(obj, t.kind)
	if !ok {
		return Variant{}, fmt.Errorf("%s is not a %s", t.qual, map[string]string{
			KindSentinel: "sentinel error variable",
			KindType:     "named error type",
			KindIface:    "named interface",
		}[t.kind])
	}
	return v, nil
}

// identityVariant is a stub variant whose package is not resolved: it is
// compared by its qualified string, and its method set is unknown.
func identityVariant(t stubToken) Variant {
	short := shortPkg(t.pkg) + "." + t.sym
	switch t.kind {
	case KindSentinel:
		return Variant{Key: t.qual, Name: short, Kind: KindSentinel}
	case KindType:
		// Its methods are unknown, so its status is too.
		return Variant{Key: t.qual, Name: short, Kind: KindType, DynamicStatus: true}
	default:
		return Variant{Key: ifacePrefix + t.qual, Name: "some " + short, Kind: KindIface}
	}
}

// shortPkg is the package name a path usually declares: its last element, or
// the element before a major-version suffix (".../pgx/v5" is "pgx"). It is the
// name the resolved variants use (types.Package.Name), so the two agree.
func shortPkg(path string) string {
	elems := strings.Split(path, "/")
	last := elems[len(elems)-1]
	if len(elems) > 1 && isMajorVersion(last) {
		return elems[len(elems)-2]
	}
	return last
}

// isMajorVersion reports whether a path element is a major-version suffix: v2, v10.
func isMajorVersion(s string) bool {
	if len(s) < 2 || s[0] != 'v' {
		return false
	}
	for _, c := range s[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// targetKey is the stub key of a function or method (origin object).
func targetKey(f *types.Func) string {
	if f.Pkg() == nil {
		return ""
	}
	if recv := f.Type().(*types.Signature).Recv(); recv != nil {
		t := types.Unalias(recv.Type())
		if ptr, ok := t.(*types.Pointer); ok {
			t = types.Unalias(ptr.Elem())
		}
		n, ok := t.(*types.Named)
		if !ok {
			return ""
		}
		return objKey(n.Obj()) + "." + f.Name()
	}
	return objKey(f)
}

// stubSet returns the stub's error set for f, if a stub names f.
func (p *pkgState) stubSet(f *types.Func) (errSet, bool) {
	if f == nil || len(p.stubs) == 0 {
		return nil, false
	}
	key := targetKey(f.Origin())
	if key == "" {
		return nil, false
	}
	s, ok := p.stubs[key]
	return s, ok
}

// stubSetVia is stubSet for a method called on a value of static type recv. A
// method that an interface gets by embedding (hash.Hash gets Write from
// io.Writer) names the embedded interface as its receiver, so a stub on the
// interface the value has, "errors (hash.Hash).Write", is looked up by recv too.
// The interfaces that recv embeds are searched as well: a hash.Hash32 is a
// hash.Hash, so the contract of hash.Hash.Write holds for it. recv may be nil,
// which gives stubSet.
func (p *pkgState) stubSetVia(f *types.Func, recv types.Type) (errSet, bool) {
	if s, ok := p.stubSet(f); ok {
		return s, true
	}
	if recv == nil || f == nil || !isInterfaceMethod(f) || len(p.stubs) == 0 {
		return nil, false
	}
	return p.stubInInterfaces(recv, f.Name(), 0)
}

// stubInInterfaces looks up the stub of method name on the named type t, then on
// the named interfaces that t embeds, recursively (depth bounds the walk).
func (p *pkgState) stubInInterfaces(t types.Type, name string, depth int) (errSet, bool) {
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() == nil || depth > 8 {
		return nil, false
	}
	if s, ok := p.stubs[objKey(named.Obj())+"."+name]; ok {
		return s, true
	}
	iface, ok := named.Underlying().(*types.Interface)
	if !ok {
		return nil, false
	}
	for i := 0; i < iface.NumEmbeddeds(); i++ {
		if s, ok := p.stubInInterfaces(iface.EmbeddedType(i), name, depth+1); ok {
			return s, true
		}
	}
	return nil, false
}

// stubLabel is the witness label of a stub-provided variant.
func stubLabel(f *types.Func) string {
	if f.Type().(*types.Signature).Recv() != nil {
		return "(" + recvTypeName(f) + ")." + f.Name() + " [stub]"
	}
	return objDisplay(f) + " [stub]"
}

// dynamicStubSet is the stub error set of a call through a value that a stub
// names: a package-level variable of func type ("pkgpath.Var"), or a value of
// a named func type ("(pkgpath.Type)"). The variable takes precedence.
func (p *pkgState) dynamicStubSet(info *types.Info, call *ast.CallExpr) (errSet, string, bool) {
	if len(p.stubs) == 0 {
		return nil, "", false
	}
	var id *ast.Ident
	switch f := unparen(call.Fun).(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		if info.Selections[f] == nil { // qualified identifier pkg.Var
			id = f.Sel
		}
	}
	if id != nil {
		if v, ok := info.Uses[id].(*types.Var); ok && v.Pkg() != nil && v.Parent() == v.Pkg().Scope() {
			if s, ok := p.stubs[v.Pkg().Path()+"."+v.Name()]; ok {
				return s, v.Name() + " [stub]", true
			}
		}
	}
	if n, ok := types.Unalias(info.TypeOf(call.Fun)).(*types.Named); ok {
		o := n.Origin().Obj()
		if o.Pkg() != nil {
			if s, ok := p.stubs[o.Pkg().Path()+"."+o.Name()]; ok {
				return s, "(" + o.Name() + ") call [stub]", true
			}
		}
	}
	return nil, "", false
}

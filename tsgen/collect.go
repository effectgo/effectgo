package tsgen

import (
	"fmt"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/packages"

	"github.com/effectgo/effectgo/errset"
	"github.com/effectgo/effectgo/internal/cache"
	"github.com/effectgo/effectgo/internal/fastcheck"
	"github.com/effectgo/effectgo/internal/fastload"
)

// Collected is the output of Collect: the result of each root package, the
// paths of the packages that have routes, and the module.
type Collected struct {
	Results  []Result
	Packages []string
	Module   string
	patterns []string
}

// Collect loads the packages of the patterns in dir (the working directory when
// empty), runs the tsgen analyzer on them, and gathers the results.
func Collect(dir string, patterns ...string) (Collected, error) {
	var c Collected
	prevFlows := errset.BuildFlows()
	errset.SetBuildFlows(false)
	defer errset.SetBuildFlows(prevFlows)

	store := cache.Open(false)
	envID := cache.EnvID()
	pl, err := fastcheck.NewPlanner([]*analysis.Analyzer{Analyzer}, fastcheck.Options{
		Store:       store,
		EnvID:       envID,
		NeedResults: true,
	})
	if err != nil {
		return c, err
	}
	loaded, err := fastload.Load(fastload.Options{
		Dir:      dir,
		Store:    store,
		EnvID:    envID,
		SkipBody: pl.SkipBody,
	}, patterns...)
	if err != nil {
		return c, err
	}
	pkgs := loaded.Initial
	if packages.PrintErrors(pkgs) > 0 {
		return c, fmt.Errorf("the packages do not load")
	}
	c.patterns, err = portablePatterns(dir, patterns)
	if err != nil {
		return c, err
	}
	graph, err := pl.Analyze(pkgs, loaded.Meta)
	if err != nil {
		return c, err
	}
	return c.gather(graph.Roots)
}

// CollectEach collects several package selections with one load and one
// analysis. Its result i equals Collect(dir, sets[i]...): every set's root
// packages are resolved first, and each result is gathered from the analysis
// of exactly those roots. NeedImports makes go list order the roots by their
// dependencies, as Collect's full load does; the module of a result is the
// module of its first root.
func CollectEach(dir string, sets [][]string) ([]Collected, error) {
	prevFlows := errset.BuildFlows()
	errset.SetBuildFlows(false)
	defer errset.SetBuildFlows(prevFlows)

	roots := make([][]string, len(sets))
	var all []string
	seen := map[string]bool{}
	for i, set := range sets {
		pkgs, err := packages.Load(&packages.Config{Mode: packages.NeedName | packages.NeedImports, Dir: dir}, set...)
		if err != nil {
			return nil, err
		}
		if packages.PrintErrors(pkgs) > 0 {
			return nil, fmt.Errorf("the packages do not load")
		}
		for _, p := range pkgs {
			roots[i] = append(roots[i], p.PkgPath)
			if !seen[p.PkgPath] {
				seen[p.PkgPath] = true
				all = append(all, p.PkgPath)
			}
		}
	}
	store := cache.Open(false)
	envID := cache.EnvID()
	pl, err := fastcheck.NewPlanner([]*analysis.Analyzer{Analyzer}, fastcheck.Options{
		Store:       store,
		EnvID:       envID,
		NeedResults: true,
	})
	if err != nil {
		return nil, err
	}
	loaded, err := fastload.Load(fastload.Options{
		Dir:      dir,
		Store:    store,
		EnvID:    envID,
		SkipBody: pl.SkipBody,
	}, all...)
	if err != nil {
		return nil, err
	}
	pkgs := loaded.Initial
	if packages.PrintErrors(pkgs) > 0 {
		return nil, fmt.Errorf("the packages do not load")
	}
	graph, err := pl.Analyze(pkgs, loaded.Meta)
	if err != nil {
		return nil, err
	}
	byPath := map[string]*fastcheck.Action{}
	for _, act := range graph.Roots {
		byPath[act.Package.PkgPath] = act
	}
	out := make([]Collected, len(sets))
	for i, set := range sets {
		var c Collected
		if c.patterns, err = portablePatterns(dir, set); err != nil {
			return nil, err
		}
		acts := make([]*fastcheck.Action, len(roots[i]))
		for j, path := range roots[i] {
			acts[j] = byPath[path]
		}
		if out[i], err = c.gather(acts); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// gather reads the analysis of the root packages, in order, into c.
func (c Collected) gather(roots []*fastcheck.Action) (Collected, error) {
	for _, act := range roots {
		if act.Err != nil {
			return c, fmt.Errorf("%s: %v", act.Package.PkgPath, act.Err)
		}
		if act.Package.Module != nil && c.Module == "" {
			c.Module = act.Package.Module.Path
		}
		r, ok := act.Result.(Result)
		if !ok {
			continue
		}
		c.Results = append(c.Results, r)
		if len(r.Routes) > 0 {
			c.Packages = append(c.Packages, act.Package.PkgPath)
		}
	}
	if c.Module == "" {
		return c, fmt.Errorf("the packages are not in a module")
	}
	return c, nil
}

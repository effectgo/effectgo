package main

import (
	"flag"
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/effectgo/effectgo/internal/cache"
	"github.com/effectgo/effectgo/internal/fastload"
	"github.com/effectgo/effectgo/internal/stubs"
)

func standaloneRunKey(toolID, envID, cwd, stubDigest string, patterns []string) string {
	parts := []string{
		cache.SchemaVersion,
		"standalone",
		toolID,
		envID,
		cwd,
		stubDigest,
		fmt.Sprintf("test=%v", includeTests),
		fmt.Sprintf("json=%v", jsonOut),
		fmt.Sprintf("c=%d", contextLines),
	}
	var af []string
	for _, a := range standaloneAnalyzers {
		a.Flags.VisitAll(func(f *flag.Flag) {
			af = append(af, a.Name+"."+f.Name+"="+f.Value.String())
		})
	}
	slices.Sort(af)
	parts = append(parts, af...)
	parts = append(parts, "--")
	parts = append(parts, patterns...)
	return cache.HashStrings(parts...)
}

func buildStandaloneManifest(
	cwd string,
	patterns []string,
	startedAtNs int64,
	loaded *fastload.Result,
	stdout, stderr []byte,
	exitCode int,
) (*cache.RunManifest, bool) {
	m := &cache.RunManifest{
		CreatedAtNs: startedAtNs,
		Stdout:      stdout,
		Stderr:      stderr,
		ExitCode:    exitCode,
	}

	dirSet := map[string]bool{}
	fileSet := map[string]bool{}
	negSet := map[string]bool{}
	incomplete := false

	addDir := func(d string) {
		if d == "" || incomplete {
			return
		}
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		if dirSet[d] {
			return
		}
		snap, ok := cache.SnapshotDir(d)
		if !ok {
			incomplete = true
			return
		}
		dirSet[d] = true
		m.WatchedDirs = append(m.WatchedDirs, snap)
	}
	addModuleTree := func(root string) {
		if root == "" || incomplete {
			return
		}
		if abs, err := filepath.Abs(root); err == nil {
			root = abs
		}
		dirs, ok := cache.WalkModuleDirs(root)
		if !ok {
			incomplete = true
			return
		}
		for _, snap := range dirs {
			if !dirSet[snap.Path] {
				dirSet[snap.Path] = true
				m.WatchedDirs = append(m.WatchedDirs, snap)
			}
		}
	}
	addSnap := func(snap cache.WatchedFile) {
		if snap.Path == "" || incomplete {
			return
		}
		if abs, err := filepath.Abs(snap.Path); err == nil {
			snap.Path = abs
		}
		if fileSet[snap.Path] {
			return
		}
		fileSet[snap.Path] = true
		m.WatchedFiles = append(m.WatchedFiles, snap)
	}
	addFile := func(p string, immutable bool) {
		if p == "" || incomplete {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if fileSet[p] {
			return
		}
		snap, ok := cache.SnapshotFile(p, nil, immutable)
		if !ok {
			incomplete = true
			return
		}
		fileSet[p] = true
		m.WatchedFiles = append(m.WatchedFiles, snap)
	}
	addFileOrNeg := func(p string) {
		if p == "" || incomplete {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if _, err := os.Stat(p); err == nil {
			addFile(p, false)
		} else if os.IsNotExist(err) {
			if !negSet[p] {
				negSet[p] = true
				m.NegativePaths = append(m.NegativePaths, p)
			}
		} else {
			incomplete = true
		}
	}

	// Watch go.work / go.work.sum along ancestor directories (matching cmd/go's
	// workspace discovery) as well as any explicit $GOWORK path.
	if gw := strings.TrimSpace(os.Getenv("GOWORK")); gw != "off" {
		if gw != "" && gw != "auto" {
			addFileOrNeg(gw)
			addFileOrNeg(gw + ".sum")
		} else {
			dir := cwd
			if abs, err := filepath.Abs(dir); err == nil {
				dir = abs
			}
			for {
				workPath := filepath.Join(dir, "go.work")
				addFileOrNeg(workPath)
				if _, err := os.Stat(workPath); err == nil {
					addFileOrNeg(filepath.Join(dir, "go.work.sum"))
					break
				}
				parent := filepath.Dir(dir)
				if parent == dir {
					break
				}
				dir = parent
			}
		}
	}

	// Watch module root (and go.mod/go.sum/effectgo.stubs/vendor) at cwd.
	modRoot := stubs.ModuleRoot(cwd)
	if modRoot != "" {
		addModuleTree(modRoot)
		addFileOrNeg(filepath.Join(modRoot, "go.mod"))
		addFileOrNeg(filepath.Join(modRoot, "go.sum"))
		addFileOrNeg(filepath.Join(modRoot, stubs.ProjectFile))
		addFileOrNeg(filepath.Join(modRoot, "vendor", "modules.txt"))
	} else {
		addModuleTree(cwd)
	}

	// Watch base directories of explicit filesystem patterns (e.g. ../other/...).
	for _, pat := range patterns {
		if dir := patternBaseDir(cwd, pat); dir != "" {
			if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
				addModuleTree(dir)
			}
		}
	}

	// Watch explicit -stubs / $EFFECTGO_STUBS files.
	for _, sp := range stubs.Paths() {
		addFile(sp, false)
	}

	// Watch all local (main, local-replace, or vendored) modules and their
	// source files, reusing pre-analysis snapshots from fastload to prevent
	// TOCTOU stale caching. Also watch <goroot>/VERSION derived from layout.
	stdVersionAdded := false
	for p, meta := range loaded.Meta {
		if incomplete {
			return nil, false
		}
		if meta.IsStd {
			if !stdVersionAdded && len(p.CompiledGoFiles) > 0 {
				if ver := stdVersionFile(p.CompiledGoFiles[0], p.PkgPath); ver != "" {
					addFile(ver, true)
					stdVersionAdded = true
				}
			}
			continue
		}
		if isImmutableModulePkg(p, modRoot, cwd) {
			continue
		}
		if p.Module != nil {
			modDir := p.Module.Dir
			if p.Module.Replace != nil && p.Module.Replace.Dir != "" {
				modDir = p.Module.Replace.Dir
			}
			if modDir != "" {
				addModuleTree(modDir)
				addFileOrNeg(filepath.Join(modDir, "go.mod"))
				addFileOrNeg(filepath.Join(modDir, "go.sum"))
				addFileOrNeg(filepath.Join(modDir, stubs.ProjectFile))
			}
		}
		for _, f := range p.CompiledGoFiles {
			if snap, ok := meta.FileSnaps[f]; ok {
				addSnap(snap)
			} else {
				addFile(f, false)
			}
			addDir(filepath.Dir(f))
		}
		for _, list := range [][]string{p.GoFiles, p.OtherFiles, p.IgnoredFiles} {
			for _, f := range list {
				if snap, ok := meta.FileSnaps[f]; ok {
					addSnap(snap)
				} else {
					addFile(f, false)
				}
				addDir(filepath.Dir(f))
			}
		}
	}
	if incomplete {
		return nil, false
	}
	return m, true
}

func patternBaseDir(cwd, pat string) string {
	if pat == "" {
		return ""
	}
	if !strings.HasPrefix(pat, ".") && !filepath.IsAbs(pat) && !strings.ContainsRune(pat, filepath.Separator) {
		return ""
	}
	p := strings.TrimSuffix(pat, "/...")
	p = strings.TrimSuffix(p, string(filepath.Separator)+"...")
	if p == "..." {
		p = "."
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	return filepath.Clean(p)
}

func isImmutableModulePkg(p *packages.Package, modRoot, cwd string) bool {
	if p == nil || p.Module == nil {
		return false
	}
	// Any package whose files live inside the workspace/module root or a
	// vendor/ tree is mutable and must be watched.
	vendorSeg := string(filepath.Separator) + "vendor" + string(filepath.Separator)
	for _, list := range [][]string{p.GoFiles, p.CompiledGoFiles} {
		for _, f := range list {
			clean := filepath.Clean(f)
			if strings.Contains(clean, vendorSeg) {
				return false
			}
			if modRoot != "" && isSubpath(modRoot, clean) {
				return false
			}
			if cwd != "" && isSubpath(cwd, clean) {
				return false
			}
		}
	}
	if p.Module.Main {
		return false
	}
	if p.Module.Replace != nil {
		// A local replace (Version == "") is mutable; a versioned replace in
		// GOMODCACHE is immutable.
		return p.Module.Replace.Version != ""
	}
	return p.Module.Version != ""
}

func isSubpath(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

func stdVersionFile(filename, importPath string) string {
	dir := filepath.Clean(filepath.Dir(filename))
	ip := filepath.FromSlash(importPath)
	for _, rel := range []string{filepath.Join("src", ip), filepath.Join("src", "vendor", ip)} {
		suffix := string(filepath.Separator) + rel
		if root, ok := strings.CutSuffix(dir, suffix); ok && root != "" {
			ver := filepath.Join(root, "VERSION")
			if _, err := os.Stat(ver); err == nil {
				return ver
			}
		}
	}
	return ""
}

func collectPkgTypes(pkgs []*packages.Package) []*types.Package {
	out := make([]*types.Package, 0, len(pkgs))
	for _, p := range pkgs {
		if p.Types != nil {
			out = append(out, p.Types)
		}
	}
	return out
}

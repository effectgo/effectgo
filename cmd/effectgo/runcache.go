package main

import (
	"flag"
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
	loaded *fastload.Result,
	stdout, stderr []byte,
	exitCode int,
) *cache.RunManifest {
	m := &cache.RunManifest{
		CreatedAtNs: time.Now().UnixNano(),
		Stdout:      stdout,
		Stderr:      stderr,
		ExitCode:    exitCode,
	}

	dirSet := map[string]bool{}
	fileSet := map[string]bool{}
	negSet := map[string]bool{}
	addDir := func(d string) {
		if d == "" {
			return
		}
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		if dirSet[d] {
			return
		}
		if snap, ok := cache.SnapshotDir(d); ok {
			dirSet[d] = true
			m.WatchedDirs = append(m.WatchedDirs, snap)
		}
	}
	addModuleTree := func(root string) {
		if root == "" {
			return
		}
		if abs, err := filepath.Abs(root); err == nil {
			root = abs
		}
		if dirs, ok := cache.WalkModuleDirs(root); ok {
			for _, snap := range dirs {
				if !dirSet[snap.Path] {
					dirSet[snap.Path] = true
					m.WatchedDirs = append(m.WatchedDirs, snap)
				}
			}
		}
	}
	addFile := func(p string, immutable bool) {
		if p == "" {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if fileSet[p] {
			return
		}
		if snap, ok := cache.SnapshotFile(p, nil, immutable); ok {
			fileSet[p] = true
			m.WatchedFiles = append(m.WatchedFiles, snap)
		}
	}
	addFileOrNeg := func(p string) {
		if p == "" {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if _, err := os.Stat(p); err == nil {
			addFile(p, false)
		} else if os.IsNotExist(err) && !negSet[p] {
			negSet[p] = true
			m.NegativePaths = append(m.NegativePaths, p)
		}
	}

	// Watch module root (and go.mod/go.sum/go.work/effectgo.stubs) at cwd.
	if modRoot := stubs.ModuleRoot(cwd); modRoot != "" {
		addModuleTree(modRoot)
		addFileOrNeg(filepath.Join(modRoot, "go.mod"))
		addFileOrNeg(filepath.Join(modRoot, "go.sum"))
		addFileOrNeg(filepath.Join(modRoot, "go.work"))
		addFileOrNeg(filepath.Join(modRoot, stubs.ProjectFile))
	} else {
		addDir(cwd)
	}
	// Watch explicit -stubs / $EFFECTGO_STUBS files.
	for _, sp := range stubs.Paths() {
		addFile(sp, false)
	}

	// Watch all local (main or local-replace) modules and their source files,
	// plus the Go installation VERSION file derived from stdlib layout.
	stdVersionAdded := false
	for p, meta := range loaded.Meta {
		if meta.IsStd {
			if !stdVersionAdded && len(p.CompiledGoFiles) > 0 {
				if ver := stdVersionFile(p.CompiledGoFiles[0], p.PkgPath); ver != "" {
					addFile(ver, true)
					stdVersionAdded = true
				}
			}
			continue
		}
		if isImmutableModulePkg(p) {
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
		for _, list := range [][]string{p.CompiledGoFiles, p.GoFiles, p.OtherFiles, p.IgnoredFiles} {
			for _, f := range list {
				addFile(f, false)
				addDir(filepath.Dir(f))
			}
		}
	}
	return m
}

func isImmutableModulePkg(p *packages.Package) bool {
	if p == nil || p.Module == nil {
		return false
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

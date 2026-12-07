package fastcheck

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"go/token"
	"go/types"
	"reflect"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/objectpath"
)

// ResolvedPos is a gob-encodable snapshot of token.Position.
type ResolvedPos struct {
	Filename string
	Offset   int
	Line     int
	Column   int
}

func (p ResolvedPos) isValid() bool { return p.Line > 0 }

func (p ResolvedPos) String() string {
	return token.Position{
		Filename: p.Filename,
		Offset:   p.Offset,
		Line:     p.Line,
		Column:   p.Column,
	}.String()
}

func resolvePos(fset *token.FileSet, pos token.Pos) ResolvedPos {
	if !pos.IsValid() || fset == nil {
		return ResolvedPos{}
	}
	p := fset.Position(pos)
	return ResolvedPos{
		Filename: p.Filename,
		Offset:   p.Offset,
		Line:     p.Line,
		Column:   p.Column,
	}
}

// ResolvedRelated is a resolved analysis.RelatedInformation.
type ResolvedRelated struct {
	Pos     ResolvedPos
	End     ResolvedPos
	Message string
}

// ResolvedTextEdit is a resolved analysis.TextEdit.
type ResolvedTextEdit struct {
	Filename string
	Start    int
	End      int
	NewText  string
}

// ResolvedFix is a resolved analysis.SuggestedFix.
type ResolvedFix struct {
	Message string
	Edits   []ResolvedTextEdit
}

// ResolvedDiag is a position-resolved analysis.Diagnostic that can be cached
// on disk and printed without retaining token.FileSet or AST syntax.
type ResolvedDiag struct {
	Pos            ResolvedPos
	End            ResolvedPos
	Category       string
	Message        string
	URL            string
	Related        []ResolvedRelated
	SuggestedFixes []ResolvedFix
}

func resolveDiag(fset *token.FileSet, a *analysis.Analyzer, d analysis.Diagnostic) ResolvedDiag {
	rd := ResolvedDiag{
		Pos:      resolvePos(fset, d.Pos),
		End:      resolvePos(fset, d.End),
		Category: d.Category,
		Message:  d.Message,
		URL:      d.URL,
	}
	if rd.URL == "" && a != nil {
		rd.URL = a.URL
	}
	for _, r := range d.Related {
		rd.Related = append(rd.Related, ResolvedRelated{
			Pos:     resolvePos(fset, r.Pos),
			End:     resolvePos(fset, r.End),
			Message: r.Message,
		})
	}
	for _, fix := range d.SuggestedFixes {
		rf := ResolvedFix{Message: fix.Message}
		for _, edit := range fix.TextEdits {
			p := fset.Position(edit.Pos)
			e := fset.Position(edit.End)
			rf.Edits = append(rf.Edits, ResolvedTextEdit{
				Filename: p.Filename,
				Start:    p.Offset,
				End:      e.Offset,
				NewText:  string(edit.NewText),
			})
		}
		rd.SuggestedFixes = append(rd.SuggestedFixes, rf)
	}
	return rd
}

type cachedObjectFact struct {
	Path    objectpath.Path
	TypeIdx int
	Data    []byte
}

type cachedPackageFact struct {
	TypeIdx int
	Data    []byte
}

type cachedAction struct {
	ObjectFacts  []cachedObjectFact
	PackageFacts []cachedPackageFact
	Diagnostics  []ResolvedDiag
	HiddenKeys   []string
}

func hasExportedFields(t reflect.Type) bool {
	if t.Kind() != reflect.Struct {
		return true
	}
	for i := range t.NumField() {
		if t.Field(i).IsExported() {
			return true
		}
	}
	return false
}

func encodeFactValue(fact analysis.Fact) ([]byte, error) {
	v := reflect.ValueOf(fact)
	elem := v.Elem()
	if !hasExportedFields(elem.Type()) {
		return nil, nil
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).EncodeValue(elem); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeFactValue(ft reflect.Type, data []byte) (analysis.Fact, error) {
	elemType := ft.Elem()
	ptr := reflect.New(elemType)
	if !hasExportedFields(elemType) {
		return ptr.Interface().(analysis.Fact), nil
	}
	if err := gob.NewDecoder(bytes.NewReader(data)).DecodeValue(ptr.Elem()); err != nil {
		return nil, err
	}
	return ptr.Interface().(analysis.Fact), nil
}

func encodeActionCache(
	a *analysis.Analyzer,
	pkg *types.Package,
	objFacts map[objectFactKey]analysis.Fact,
	pkgFacts map[packageFactKey]analysis.Fact,
	diags []ResolvedDiag,
	hiddenKeys []string,
) ([]byte, error) {
	typeIndex := make(map[reflect.Type]int, len(a.FactTypes))
	for i, ft := range a.FactTypes {
		typeIndex[reflect.TypeOf(ft)] = i
	}

	ca := cachedAction{
		Diagnostics: diags,
		HiddenKeys:  hiddenKeys,
	}

	if len(a.FactTypes) > 0 && pkg != nil {
		enc := new(objectpath.Encoder)
		for k, fact := range objFacts {
			if k.obj.Pkg() != pkg {
				continue
			}
			idx, ok := typeIndex[k.typ]
			if !ok {
				continue
			}
			path, err := enc.For(k.obj)
			if err != nil {
				// Objects unreachable via objectpath cannot be named by
				// importers (matching unitchecker / go vet semantics).
				continue
			}
			raw, err := encodeFactValue(fact)
			if err != nil {
				return nil, err
			}
			ca.ObjectFacts = append(ca.ObjectFacts, cachedObjectFact{
				Path:    path,
				TypeIdx: idx,
				Data:    raw,
			})
		}
		for k, fact := range pkgFacts {
			if k.pkg != pkg {
				continue
			}
			idx, ok := typeIndex[k.typ]
			if !ok {
				continue
			}
			raw, err := encodeFactValue(fact)
			if err != nil {
				return nil, err
			}
			ca.PackageFacts = append(ca.PackageFacts, cachedPackageFact{
				TypeIdx: idx,
				Data:    raw,
			})
		}
	}

	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&ca); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func unmarshalActionCache(a *analysis.Analyzer, raw []byte) (*cachedAction, error) {
	var ca cachedAction
	if err := gob.NewDecoder(bytes.NewReader(raw)).Decode(&ca); err != nil {
		return nil, err
	}
	for _, cof := range ca.ObjectFacts {
		if cof.TypeIdx < 0 || cof.TypeIdx >= len(a.FactTypes) {
			return nil, fmt.Errorf("invalid object fact type index %d", cof.TypeIdx)
		}
	}
	for _, cpf := range ca.PackageFacts {
		if cpf.TypeIdx < 0 || cpf.TypeIdx >= len(a.FactTypes) {
			return nil, fmt.Errorf("invalid package fact type index %d", cpf.TypeIdx)
		}
	}
	return &ca, nil
}

func hydrateActionCache(
	a *analysis.Analyzer,
	pkg *types.Package,
	ca *cachedAction,
) (
	objFacts map[objectFactKey]analysis.Fact,
	pkgFacts map[packageFactKey]analysis.Fact,
	diags []ResolvedDiag,
	hiddenKeys []string,
	err error,
) {
	objFacts = make(map[objectFactKey]analysis.Fact, len(ca.ObjectFacts))
	pkgFacts = make(map[packageFactKey]analysis.Fact, len(ca.PackageFacts))

	for _, cof := range ca.ObjectFacts {
		if cof.TypeIdx < 0 || cof.TypeIdx >= len(a.FactTypes) {
			return nil, nil, nil, nil, fmt.Errorf("invalid object fact type index %d", cof.TypeIdx)
		}
		if pkg == nil {
			return nil, nil, nil, nil, fmt.Errorf("nil package for object fact %q", cof.Path)
		}
		obj, err := objectpath.Object(pkg, cof.Path)
		if err != nil {
			// Unexported package-level types that are not reachable from the
			// package's exported API are omitted by gcexportdata (matching
			// golang.org/x/tools/internal/facts). Skip them; an unresolved
			// exported root path indicates cache corruption or mismatch.
			if !isExportedObjectPath(cof.Path) {
				continue
			}
			return nil, nil, nil, nil, fmt.Errorf("resolving cached fact object %q: %w", cof.Path, err)
		}
		ft := reflect.TypeOf(a.FactTypes[cof.TypeIdx])
		fact, err := decodeFactValue(ft, cof.Data)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		objFacts[objectFactKey{obj: obj, typ: ft}] = fact
	}
	for _, cpf := range ca.PackageFacts {
		if cpf.TypeIdx < 0 || cpf.TypeIdx >= len(a.FactTypes) {
			return nil, nil, nil, nil, fmt.Errorf("invalid package fact type index %d", cpf.TypeIdx)
		}
		ft := reflect.TypeOf(a.FactTypes[cpf.TypeIdx])
		fact, err := decodeFactValue(ft, cpf.Data)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		pkgFacts[packageFactKey{pkg: pkg, typ: ft}] = fact
	}
	return objFacts, pkgFacts, ca.Diagnostics, ca.HiddenKeys, nil
}

func isExportedObjectPath(p objectpath.Path) bool {
	s := string(p)
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = s[:i]
	}
	return token.IsExported(s)
}

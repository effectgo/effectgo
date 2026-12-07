package fastcheck

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// PrintText emits diagnostics in the exact plain-text format of
// checker.Graph.PrintText, including deduplication across test variants and
// optional -c source context lines.
func (g *Graph) PrintText(w io.Writer, contextLines int) error {
	type key struct {
		pos      ResolvedPos
		end      ResolvedPos
		analyzer *analysis.Analyzer
		message  string
	}
	seen := make(map[key]bool)
	var buf bytes.Buffer
	g.forEach(func(act *Action) {
		if act.Err != nil {
			fmt.Fprintf(w, "%s: %v\n", act.Analyzer.Name, act.Err)
			return
		}
		if !act.IsRoot {
			return
		}
		for _, diag := range act.Diagnostics {
			k := key{diag.Pos, diag.End, act.Analyzer, diag.Message}
			if seen[k] {
				continue
			}
			seen[k] = true
			printPlain(&buf, contextLines, diag)
		}
	})
	_, err := w.Write(buf.Bytes())
	return err
}

func printPlain(out *bytes.Buffer, contextLines int, diag ResolvedDiag) {
	emit := func(pos, end ResolvedPos, message string) {
		fmt.Fprintf(out, "%s: %s\n", pos.String(), message)
		if contextLines >= 0 {
			if !end.isValid() {
				end = pos
			}
			data, _ := os.ReadFile(pos.Filename)
			lines := strings.Split(string(data), "\n")
			for i := pos.Line - contextLines; i <= end.Line+contextLines; i++ {
				if 1 <= i && i <= len(lines) {
					fmt.Fprintf(out, "%d\t%s\n", i, lines[i-1])
				}
			}
		}
	}
	emit(diag.Pos, diag.End, diag.Message)
	for _, rel := range diag.Related {
		emit(rel.Pos, rel.End, "\t"+rel.Message)
	}
}

type jsonError struct {
	Err string `json:"error"`
}

type jsonTextEdit struct {
	Filename string `json:"filename"`
	Start    int    `json:"start"`
	End      int    `json:"end"`
	New      string `json:"new"`
}

type jsonSuggestedFix struct {
	Message string         `json:"message"`
	Edits   []jsonTextEdit `json:"edits"`
}

type jsonRelated struct {
	Posn    string `json:"posn"`
	End     string `json:"end"`
	Message string `json:"message"`
}

type jsonDiagnostic struct {
	Category       string             `json:"category,omitempty"`
	Posn           string             `json:"posn"`
	End            string             `json:"end"`
	Message        string             `json:"message"`
	SuggestedFixes []jsonSuggestedFix `json:"suggested_fixes,omitempty"`
	Related        []jsonRelated      `json:"related,omitempty"`
}

// PrintJSON emits diagnostics in the exact JSON format of
// checker.Graph.PrintJSON.
func (g *Graph) PrintJSON(w io.Writer) error {
	tree := make(map[string]map[string]any)
	g.forEach(func(act *Action) {
		var v any
		if act.Err != nil {
			v = jsonError{Err: act.Err.Error()}
		} else if act.IsRoot && len(act.Diagnostics) > 0 {
			diags := make([]jsonDiagnostic, 0, len(act.Diagnostics))
			for _, d := range act.Diagnostics {
				var fixes []jsonSuggestedFix
				for _, fix := range d.SuggestedFixes {
					var edits []jsonTextEdit
					for _, edit := range fix.Edits {
						edits = append(edits, jsonTextEdit{
							Filename: edit.Filename,
							Start:    edit.Start,
							End:      edit.End,
							New:      edit.NewText,
						})
					}
					fixes = append(fixes, jsonSuggestedFix{Message: fix.Message, Edits: edits})
				}
				var related []jsonRelated
				for _, r := range d.Related {
					end := r.End
					if !end.isValid() {
						end = r.Pos
					}
					related = append(related, jsonRelated{
						Posn:    r.Pos.String(),
						End:     end.String(),
						Message: r.Message,
					})
				}
				end := d.End
				if !end.isValid() {
					end = d.Pos
				}
				diags = append(diags, jsonDiagnostic{
					Category:       d.Category,
					Posn:           d.Pos.String(),
					End:            end.String(),
					Message:        d.Message,
					SuggestedFixes: fixes,
					Related:        related,
				})
			}
			v = diags
		}
		if v != nil {
			m, ok := tree[act.Package.ID]
			if !ok {
				m = make(map[string]any)
				tree[act.Package.ID] = m
			}
			m[act.Analyzer.Name] = v
		}
	})
	data, err := json.MarshalIndent(tree, "", "\t")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", data)
	return err
}

// CountFindings returns the number of failed actions in the graph and the
// number of distinct root diagnostics, matching cmd/effectgo's countFindings.
func (g *Graph) CountFindings() (numErrors, findings int) {
	type key struct {
		pos, end, analyzer, msg string
	}
	seen := map[key]bool{}
	g.forEach(func(act *Action) {
		switch {
		case act.Err != nil:
			numErrors++
		case act.IsRoot:
			for _, d := range act.Diagnostics {
				k := key{
					d.Pos.String(),
					d.End.String(),
					act.Analyzer.Name,
					d.Message,
				}
				if !seen[k] {
					seen[k] = true
					findings++
				}
			}
		}
	})
	return numErrors, findings
}

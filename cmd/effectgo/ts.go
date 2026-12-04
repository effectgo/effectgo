package main

// The ts subcommand. tsgen.Collect loads the packages and runs the analyzer on
// them, so the routes of every package are written to one file. With -batch,
// tsgen.CollectEach loads and analyzes the packages of several clients once and
// writes one file per client.

import (
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/effectgo/effectgo/tsgen"
)

// runTS implements `effectgo ts [-o FILE] [-name NAME] [packages]` and
// `effectgo ts -batch FILE`. It returns the exit status: 0 on success, 1 when the
// packages do not load or the routes cannot be generated, 2 on a usage error.
func runTS(args []string) int {
	fs := flag.NewFlagSet("effectgo ts", flag.ContinueOnError)
	outPath := fs.String("o", "", "write the TypeScript file to this path (default: stdout)")
	name := fs.String("name", "", "the name of the API (default: the last element of the module path)")
	batch := fs.String("batch", "", "generate every client listed in this file, one per line: NAME OUTPUT PATTERN...")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := checkFlagOrder("ts", fs, args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if *batch != "" {
		if *outPath != "" || *name != "" || fs.NArg() > 0 {
			fmt.Fprintln(os.Stderr, "effectgo ts: -batch takes no -o, -name or package patterns; list them in the file")
			return 2
		}
		return runTSBatch(*batch)
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	text, err := generateTS(patterns, *name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "effectgo ts: %v\n", err)
		return 1
	}
	if *outPath == "" {
		fmt.Print(text)
		return 0
	}
	if err := os.WriteFile(*outPath, []byte(text), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "effectgo ts: %v\n", err)
		return 1
	}
	return 0
}

// generateTS collects the routes of the packages and writes the file. The API
// name defaults to the last element of the module path.
func generateTS(patterns []string, api string) (string, error) {
	c, err := tsgen.Collect("", patterns...)
	if err != nil {
		return "", err
	}
	if api == "" {
		api = path.Base(c.Module)
	}
	return c.Generate(api)
}

// batchClient is one line of a -batch file.
type batchClient struct {
	name, output string
	patterns     []string
}

// readBatch parses a -batch file: one client per line as NAME OUTPUT PATTERN...,
// separated by spaces; blank lines and lines starting with # are skipped. Names
// and outputs must be unique.
func readBatch(file string) ([]batchClient, error) {
	body, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var clients []batchClient
	names, outputs := map[string]bool{}, map[string]bool{}
	for i, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		if len(fields) < 3 {
			return nil, fmt.Errorf("%s line %d: want NAME OUTPUT PATTERN...", file, i+1)
		}
		c := batchClient{name: fields[0], output: fields[1], patterns: fields[2:]}
		if names[c.name] {
			return nil, fmt.Errorf("%s line %d: client %q is listed twice", file, i+1, c.name)
		}
		if outputs[filepath.Clean(c.output)] {
			return nil, fmt.Errorf("%s line %d: output %q is listed twice", file, i+1, c.output)
		}
		names[c.name], outputs[filepath.Clean(c.output)] = true, true
		clients = append(clients, c)
	}
	if len(clients) == 0 {
		return nil, fmt.Errorf("%s lists no clients", file)
	}
	return clients, nil
}

// runTSBatch generates every client of the file from one load and one analysis.
// Each file has the bytes a separate `ts -name NAME -o OUTPUT PATTERN...` writes.
// Nothing is written unless every client generates; a failed write can leave
// the files before it written.
func runTSBatch(file string) int {
	clients, err := readBatch(file)
	if err != nil {
		fmt.Fprintf(os.Stderr, "effectgo ts: %v\n", err)
		return 2
	}
	sets := make([][]string, len(clients))
	for i, c := range clients {
		sets[i] = c.patterns
	}
	collected, err := tsgen.CollectEach("", sets)
	if err != nil {
		fmt.Fprintf(os.Stderr, "effectgo ts: %v\n", err)
		return 1
	}
	texts := make([]string, len(clients))
	failed := false
	for i, c := range clients {
		if texts[i], err = collected[i].Generate(c.name); err != nil {
			fmt.Fprintf(os.Stderr, "effectgo ts: %s: %v\n", c.name, err)
			failed = true
		}
	}
	if failed {
		return 1
	}
	for i, c := range clients {
		if err := os.WriteFile(c.output, []byte(texts[i]), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "effectgo ts: %v\n", err)
			return 1
		}
	}
	return 0
}

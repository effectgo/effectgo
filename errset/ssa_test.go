package errset_test

import (
	"testing"

	"github.com/effectgo/effectgo/errset"
	"golang.org/x/tools/go/analysis/analysistest"
)

// The SSA engine's flow-sensitive expectations (testdata/src/ssaflow).
func TestSSAFlowSensitive(t *testing.T) {
	setFlag(t, "engine", "ssa")
	setFlag(t, "report", "true")
	analysistest.Run(t, testdata(t), errset.Analyzer, "ssaflow")
}

// Named results captured or deferred (testdata/src/deferflow): a deferred
// closure that reads the result does not widen it; one that writes it adds
// what it writes.
func TestSSADeferredNamedResults(t *testing.T) {
	setFlag(t, "engine", "ssa")
	setFlag(t, "report", "true")
	analysistest.Run(t, testdata(t), errset.Analyzer, "deferflow")
}

func TestSSANoBuildFlowsPreservesErrorSets(t *testing.T) {
	old := errset.BuildFlows()
	errset.SetBuildFlows(false)
	t.Cleanup(func() { errset.SetBuildFlows(old) })
	setFlag(t, "engine", "ssa")
	setFlag(t, "report", "true")
	results := analysistest.Run(t, testdata(t), errset.Analyzer, "ssaflow")
	for _, r := range results {
		res, ok := r.Result.(errset.Result)
		if !ok {
			t.Fatalf("unexpected result type %T", r.Result)
		}
		if len(res.Flows) != 0 {
			t.Errorf("expected empty Flows when BuildFlows=false, got %d entries", len(res.Flows))
		}
	}
}

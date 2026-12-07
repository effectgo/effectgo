package hidden

import (
	"go/types"
	"slices"
	"testing"
)

func TestKeysAndAddAll(t *testing.T) {
	p1 := types.NewPackage("example.com/p1", "p1")
	p2 := types.NewPackage("example.com/p2", "p2")
	Add("test-hidden", p1, "b")
	Add("test-hidden", p1, "a")
	Add("test-hidden", p1, "a")
	got := Keys("test-hidden", p1)
	want := []string{"a", "b"}
	if !slices.Equal(got, want) {
		t.Fatalf("Keys(p1) = %v, want %v", got, want)
	}
	AddAll("test-hidden", p2, got)
	if !slices.Equal(Keys("test-hidden", p2), want) {
		t.Fatalf("Keys(p2) = %v, want %v", Keys("test-hidden", p2), want)
	}
	if n := Total("test-hidden", []*types.Package{p1, p2}); n != 2 {
		t.Fatalf("Total = %d, want 2", n)
	}
}

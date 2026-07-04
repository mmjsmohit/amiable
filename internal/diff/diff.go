package diff

import (
	"github.com/sergi/go-diff/diffmatchpatch"
)

// ComputeDiff computes the unified diff between text1 (old) and text2 (new)
func ComputeDiff(text1, text2 string) string {
	dmp := diffmatchpatch.New()
	patches := dmp.PatchMake(text1, text2)
	return dmp.PatchToText(patches)
}

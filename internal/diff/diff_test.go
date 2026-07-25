package diff

import (
	"strings"
	"testing"
)

func TestComputeDiffAddition(t *testing.T) {
	oldText := ""
	newText := "line one\nline two\n"

	result := ComputeDiff(oldText, newText)
	if result == "" {
		t.Fatal("expected non-empty diff for addition")
	}
	if !strings.Contains(result, "line one") && !strings.Contains(result, "line two") {
		t.Errorf("diff output should reference added content, got: %q", result)
	}
	// Unified diff patch header should indicate an insertion hunk starting near line 1.
	if !strings.HasPrefix(result, "@@") {
		t.Errorf("expected diff to start with a hunk header (@@...), got: %q", result)
	}
}

func TestComputeDiffDeletion(t *testing.T) {
	oldText := "line one\nline two\n"
	newText := ""

	result := ComputeDiff(oldText, newText)
	if result == "" {
		t.Fatal("expected non-empty diff for deletion")
	}
	if !strings.HasPrefix(result, "@@") {
		t.Errorf("expected diff to start with a hunk header (@@...), got: %q", result)
	}
}

func TestComputeDiffModification(t *testing.T) {
	oldText := "const x = 1;\nconst y = 2;\n"
	newText := "const x = 1;\nconst y = 3;\n"

	result := ComputeDiff(oldText, newText)
	if result == "" {
		t.Fatal("expected non-empty diff for modification")
	}
	if !strings.HasPrefix(result, "@@") {
		t.Errorf("expected diff to contain a hunk header, got: %q", result)
	}
	// The patch text should reference both the removed and added line via +/- markers.
	if !strings.Contains(result, "-") || !strings.Contains(result, "+") {
		t.Errorf("expected diff to contain both - and + markers, got: %q", result)
	}
}

func TestComputeDiffNoChange(t *testing.T) {
	text := "identical content\nacross both versions\n"

	result := ComputeDiff(text, text)
	if result != "" {
		t.Errorf("expected empty diff for identical inputs, got: %q", result)
	}
}

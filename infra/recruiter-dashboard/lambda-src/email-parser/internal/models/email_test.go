package models

import "testing"

// TestGenerateDedupKey_UnknownPlaceholder pins the key every all-Unknown extraction
// shares. The evals data-quality report (PLACEHOLDER_DEDUP_KEY) counts those rows
// apart and pins the same literal, so a change here must be mirrored there.
func TestGenerateDedupKey_UnknownPlaceholder(t *testing.T) {
	tests := []struct {
		name, email, title string
	}{
		{"as stored", "Unknown", "Unknown"},
		{"case and space are normalized", "  UNKNOWN ", "unknown  "},
	}
	const want = "865a9e4873caf3a5eaf4a3a7a6cd0fba"
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := GenerateDedupKey(tt.email, tt.title); got != want {
				t.Errorf("GenerateDedupKey(%q, %q) = %q, want %q", tt.email, tt.title, got, want)
			}
		})
	}
}

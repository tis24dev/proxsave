package orchestrator

import "testing"

// Review finding 5: the dedup manifest names a file as stored, trailing space included.
func TestProcessEntries_ExtractedSetKeepsTheNameAsStored(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	_, set := runProcessEntries(t, root, []rpEntry{rpFile("./etc/app.conf ", "x"), rpFile("./etc/./b", "y")})
	if !set["etc/app.conf "] {
		t.Fatalf("extractedSet lacks the name as stored: %v", set)
	}
	if !set["etc/b"] {
		t.Fatalf("extractedSet lacks the cleaned name: %v", set)
	}
}

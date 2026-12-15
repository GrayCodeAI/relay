package identity

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGetOrCreateAnonymousUserID_PersistsAndRecoversCorrupt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	id1, err := GetOrCreateAnonymousUserID(dir)
	if err != nil || !uuidPattern.MatchString(id1) {
		t.Fatalf("unexpected first ID: %q err=%v", id1, err)
	}
	id2, err := GetOrCreateAnonymousUserID(dir)
	if err != nil || id2 != id1 {
		t.Fatalf("expected stable ID %q, got %q err=%v", id1, id2, err)
	}

	// Corrupt disk file in a fresh directory is replaced cleanly.
	dir2 := t.TempDir()
	fpath := filepath.Join(dir2, AnonymousUserIDFileName)
	if err := os.WriteFile(fpath, []byte("not-a-uuid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	id3, err := GetOrCreateAnonymousUserID(dir2)
	if err != nil || !uuidPattern.MatchString(id3) {
		t.Fatalf("expected recovered UUID, got %q err=%v", id3, err)
	}
}

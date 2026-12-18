package hook

import (
	"os"
	"path/filepath"
	"testing"

	"qoder-codecount/pkg/attribution"
)

func TestCompletionFileReplacement(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.go")
	if err := os.WriteFile(p, []byte("abc\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var disk completionDisk
	first := disk.fingerprints(p)
	if len(first) == 0 {
		t.Fatal("missing fingerprints")
	}
	if err := os.WriteFile(p+".tmp", []byte("xyz\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mt := disk.info.ModTime()
	if err := os.Chtimes(p+".tmp", mt, mt); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		t.Fatal(err)
	}
	got := disk.fingerprints(p)
	if len(got) == 0 || got[0] != attribution.Fingerprint("xyz") {
		t.Fatalf("stale fingerprints %v", got)
	}
}

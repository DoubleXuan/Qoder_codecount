package gitutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLongAmendReflog(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "logs"), 0700); err != nil {
		t.Fatal(err)
	}
	old, newSHA := strings.Repeat("a", 40), strings.Repeat("b", 40)
	log := strings.Repeat("old previous test\tcommit: earlier\r\n", 1000) + old + " " + newSHA + " user\tcommit (amend): " + strings.Repeat("x", 18000) + "\r\n"
	if err := os.WriteFile(filepath.Join(dir, "logs", "HEAD"), []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	reason, prior := DetectLocalRewrite(dir, dir, newSHA, "")
	if reason != "amend" || len(prior) != 1 || prior[0] != old {
		t.Fatalf("%s %v", reason, prior)
	}
}

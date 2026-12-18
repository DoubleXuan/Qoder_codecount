package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadOnlyToolDoesNotOpenDatabase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("QODER_CODECOUNT_HOME", home)
	old := os.Stdin
	defer func() { os.Stdin = old }()
	for _, event := range []string{"pre-tool", "post-tool"} {
		file, err := os.CreateTemp(home, "input")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteString(`{"tool_name":"Read","tool_input":{"file_path":"example.go"}}`); err != nil {
			t.Fatal(err)
		}
		if _, err := file.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		os.Stdin = file
		err = runQoderHook([]string{event})
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(home, "local.db")); !os.IsNotExist(err) {
			t.Fatalf("%s opened the database: %v", event, err)
		}
	}
}

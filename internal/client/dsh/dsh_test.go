package dsh

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallInspectUninstall(t *testing.T) {
	tmp := t.TempDir()
	dshHome := filepath.Join(tmp, "dsh-home")
	pluginDir := filepath.Join(tmp, "dsh-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(`{"name":"test"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	webDir := filepath.Join(dshHome, "profiles", "web")
	headlessDir := filepath.Join(dshHome, "profiles", "headless")
	if err := os.MkdirAll(webDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(headlessDir, 0o755); err != nil {
		t.Fatal(err)
	}

	existingPatch := "# user custom config\n- id: agent-default-model\n  config:\n    model: deepseek-v4\n"
	webPatch := filepath.Join(webDir, "cordis.patch.yml")
	if err := os.WriteFile(webPatch, []byte(existingPatch), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DSH_HOME", dshHome)

	// 1. Install across all discovered profiles
	updated, err := Install(InstallOptions{
		PluginPath: pluginDir,
		CLIPath:    "/usr/local/bin/qoder-codecount",
		ToolPrefix: "dsh:",
	})
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if len(updated) != 2 {
		t.Fatalf("expected 2 updated patch files, got %d: %v", len(updated), updated)
	}

	gotWeb, err := os.ReadFile(webPatch)
	if err != nil {
		t.Fatal(err)
	}
	webText := string(gotWeb)
	if !strings.Contains(webText, "# user custom config") || !strings.Contains(webText, "model: deepseek-v4") {
		t.Fatalf("existing user config was not preserved:\n%s", webText)
	}
	if !strings.Contains(webText, blockBegin) || !strings.Contains(webText, "- insert:\n    - id: qoder-codecount-dsh") {
		t.Fatalf("managed insert block missing:\n%s", webText)
	}

	// 2. Re-installing is idempotent (updates block in place without duplicating)
	if _, err := Install(InstallOptions{
		PluginPath: pluginDir,
		CLIPath:    "/opt/bin/qoder-codecount",
		Debug:      true,
	}); err != nil {
		t.Fatalf("second Install failed: %v", err)
	}
	gotWeb2, _ := os.ReadFile(webPatch)
	if strings.Count(string(gotWeb2), blockBegin) != 1 {
		t.Fatalf("expected exactly 1 managed block after idempotent re-install:\n%s", string(gotWeb2))
	}
	if !strings.Contains(string(gotWeb2), `cliPath: "/opt/bin/qoder-codecount"`) || !strings.Contains(string(gotWeb2), "debug: true") {
		t.Fatalf("updated config not reflected:\n%s", string(gotWeb2))
	}

	// 3. Inspect reports both profiles active and managed
	st, err := Inspect()
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if !st.HomeFound || len(st.Profiles) != 2 {
		t.Fatalf("unexpected inspect status: %+v", st)
	}
	for _, p := range st.Profiles {
		if !p.Active || !p.Managed {
			t.Fatalf("expected profile %s to be active & managed, got %+v", p.Name, p)
		}
	}

	// 4. Uninstall cleanly removes only the managed block
	removed, err := Uninstall()
	if err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if len(removed) != 2 {
		t.Fatalf("expected 2 cleaned patch files, got %d", len(removed))
	}
	afterUninstall, _ := os.ReadFile(webPatch)
	if string(afterUninstall) != existingPatch {
		t.Fatalf("expected user patch restored exactly.\nwant:\n%q\ngot:\n%q", existingPatch, string(afterUninstall))
	}
}

func TestInstallRejectsDuplicateUnmanagedEntry(t *testing.T) {
	tmp := t.TempDir()
	dshHome := filepath.Join(tmp, "dsh-home")
	profDir := filepath.Join(dshHome, "profiles", "cli")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	patchPath := filepath.Join(profDir, "cordis.patch.yml")
	if err := os.WriteFile(patchPath, []byte("- insert:\n    - id: qoder-codecount-dsh\n      name: custom\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DSH_HOME", dshHome)

	if _, err := Install(InstallOptions{
		PluginPath: "@internal/qoder-codecount-dsh",
	}); err == nil {
		t.Fatal("expected error when unmanaged qoder-codecount-dsh entry already exists")
	}
}

func TestInstallExplicitProfileCreatesDir(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("DSH_HOME", filepath.Join(tmp, "new-dsh"))

	updated, err := Install(InstallOptions{
		PluginPath: "@internal/qoder-codecount-dsh",
		Profile:    "headless",
	})
	if err != nil {
		t.Fatalf("Install with explicit profile failed: %v", err)
	}
	if len(updated) != 1 || !strings.HasSuffix(filepath.ToSlash(updated[0]), "profiles/headless/cordis.patch.yml") {
		t.Fatalf("unexpected updated paths: %v", updated)
	}
	if _, err := os.Stat(updated[0]); err != nil {
		t.Fatalf("expected created patch file: %v", err)
	}
}

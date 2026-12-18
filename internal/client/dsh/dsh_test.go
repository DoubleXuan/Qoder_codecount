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
	if err := os.WriteFile(filepath.Join(pluginDir, "index.js"), []byte("module.exports = {}\n"), 0o644); err != nil {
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
	if !strings.Contains(webText, blockBegin) || !strings.Contains(webText, "- insert:\n    - id: dsh-fos-codecount") {
		t.Fatalf("managed insert block missing:\n%s", webText)
	}
	if !strings.Contains(webText, filepath.ToSlash(filepath.Join(pluginDir, "index.js"))) {
		t.Fatalf("expected plugin entry file path in managed block:\n%s", webText)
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
		if !p.Active || !p.Managed || p.Invalid {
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
	if err := os.WriteFile(patchPath, []byte("- insert:\n    - id: dsh-fos-codecount\n      name: custom\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DSH_HOME", dshHome)

	if _, err := Install(InstallOptions{
		PluginPath: "@internal/dsh-fos-codecount",
	}); err == nil {
		t.Fatal("expected error when unmanaged dsh-fos-codecount entry already exists")
	}
}

func TestInstallExplicitProfileCreatesDir(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("DSH_HOME", filepath.Join(tmp, "new-dsh"))

	updated, err := Install(InstallOptions{
		PluginPath: "@internal/dsh-fos-codecount",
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

func TestInstallDefaultEmptyProfilePatch(t *testing.T) {
	tmp := t.TempDir()
	dshHome := filepath.Join(tmp, "dsh-home")
	pluginDir := filepath.Join(tmp, "dsh-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(`{"name":"test","main":"./index.js"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "index.js"), []byte("module.exports = {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	webDir := filepath.Join(dshHome, "profiles", "web")
	if err := os.MkdirAll(webDir, 0o755); err != nil {
		t.Fatal(err)
	}
	defaultPatch := "# Your patch layer for this dsh profile.\n# Top-level YAML array of patch ops.\n[]\n"
	webPatch := filepath.Join(webDir, "cordis.patch.yml")
	if err := os.WriteFile(webPatch, []byte(defaultPatch), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DSH_HOME", dshHome)

	if _, err := Install(InstallOptions{PluginPath: pluginDir, CLIPath: "/usr/local/bin/qoder-codecount"}); err != nil {
		t.Fatalf("Install on default [] profile failed: %v", err)
	}
	got, err := os.ReadFile(webPatch)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, "# Your patch layer for this dsh profile.") {
		t.Fatalf("comments were not preserved:\n%s", text)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "[]" {
			t.Fatalf("standalone [] was not removed after install:\n%s", text)
		}
	}
	if strings.Count(text, blockBegin) != 1 || strings.Count(text, blockEnd) != 1 {
		t.Fatalf("expected one managed block:\n%s", text)
	}
	if !strings.Contains(text, filepath.ToSlash(filepath.Join(pluginDir, "index.js"))) {
		t.Fatalf("expected plugin entry file path:\n%s", text)
	}

	// Re-install must stay idempotent and keep the file valid.
	if _, err := Install(InstallOptions{PluginPath: pluginDir, CLIPath: "/opt/bin/qoder-codecount"}); err != nil {
		t.Fatalf("re-install failed: %v", err)
	}
	got2, _ := os.ReadFile(webPatch)
	text2 := string(got2)
	if strings.Count(text2, blockBegin) != 1 {
		t.Fatalf("expected one managed block after reinstall:\n%s", text2)
	}
	for _, line := range strings.Split(text2, "\n") {
		if strings.TrimSpace(line) == "[]" {
			t.Fatalf("standalone [] reappeared after reinstall:\n%s", text2)
		}
	}

	// Uninstall must restore a valid YAML array, not a comment-only document.
	if _, err := Uninstall(); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	got3, _ := os.ReadFile(webPatch)
	text3 := string(got3)
	hasEmptyArray := false
	for _, line := range strings.Split(text3, "\n") {
		if strings.TrimSpace(line) == "[]" {
			hasEmptyArray = true
		}
	}
	if strings.Contains(text3, "dsh-fos-codecount") {
		t.Fatalf("managed block was not removed:\n%s", text3)
	}
	if !hasEmptyArray {
		t.Fatalf("expected restored [] empty array after uninstall:\n%s", text3)
	}
}

func TestInstallResolvesCustomMainEntry(t *testing.T) {
	tmp := t.TempDir()
	pluginDir := filepath.Join(tmp, "dsh-plugin")
	if err := os.MkdirAll(filepath.Join(pluginDir, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(`{"name":"test","main":"lib/entry.js"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(pluginDir, "lib", "entry.js")
	if err := os.WriteFile(entry, []byte("module.exports = {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dshHome := filepath.Join(tmp, "dsh-home")
	profDir := filepath.Join(dshHome, "profiles", "web")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	patchPath := filepath.Join(profDir, "cordis.patch.yml")
	if err := os.WriteFile(patchPath, []byte("[]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DSH_HOME", dshHome)

	if _, err := Install(InstallOptions{PluginPath: pluginDir}); err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	got, err := os.ReadFile(patchPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), filepath.ToSlash(entry)) {
		t.Fatalf("expected custom main entry path %s in patch:\n%s", entry, string(got))
	}
}

func TestInspectAndRepairMixedFlowList(t *testing.T) {
	tmp := t.TempDir()
	dshHome := filepath.Join(tmp, "dsh-home")
	profDir := filepath.Join(dshHome, "profiles", "web")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	patchPath := filepath.Join(profDir, "cordis.patch.yml")
	broken := "# comment\n[]\n\n" + blockBegin + "\n- insert:\n    - id: dsh-fos-codecount\n      name: /tmp/dsh-plugin\n" + blockEnd + "\n"
	if err := os.WriteFile(patchPath, []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}

	pluginDir := filepath.Join(tmp, "dsh-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(`{"name":"test"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "index.js"), []byte("module.exports = {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DSH_HOME", dshHome)

	st, err := Inspect()
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if len(st.Profiles) != 1 || !st.Profiles[0].Invalid || st.Profiles[0].Active {
		t.Fatalf("expected broken profile to be flagged invalid/inactive, got %+v", st.Profiles)
	}

	if _, err := Install(InstallOptions{PluginPath: pluginDir}); err != nil {
		t.Fatalf("Install repair failed: %v", err)
	}

	st, err = Inspect()
	if err != nil {
		t.Fatalf("Inspect after repair failed: %v", err)
	}
	if len(st.Profiles) != 1 || st.Profiles[0].Invalid || !st.Profiles[0].Active || !st.Profiles[0].Managed {
		t.Fatalf("expected repaired profile active, got %+v", st.Profiles)
	}
	got, _ := os.ReadFile(patchPath)
	for _, line := range strings.Split(string(got), "\n") {
		if strings.TrimSpace(line) == "[]" {
			t.Fatalf("standalone [] remained after repair:\n%s", string(got))
		}
	}
}

package installer

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func isolatedGit(t *testing.T) (root, repo string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git is required")
	}
	root = t.TempDir()
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			// Restore the caller's environment when the test ends, but don't use
			// it to discover configuration, worktrees, templates or credentials.
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	for key, value := range map[string]string{
		"HOME": root, "USERPROFILE": root, "XDG_CONFIG_HOME": filepath.Join(root, "xdg"),
		"GIT_CONFIG_GLOBAL": filepath.Join(root, "gitconfig"), "GIT_CONFIG_NOSYSTEM": "1",
		"QODER_CODECOUNT_HOME": filepath.Join(root, "qoder hooks"),
		"QODER_CONFIG_DIR":     filepath.Join(root, "ide"), "QODERCN_CONFIG_DIR": filepath.Join(root, "cli"),
	} {
		t.Setenv(key, value)
	}
	t.Chdir(root)
	repo = filepath.Join(root, "test repository")
	runGit(t, root, "init", "--quiet", "--template=", repo)
	runGit(t, repo, "config", "user.name", "Hook Test")
	runGit(t, repo, "config", "user.email", "hook-test@example.invalid")
	return root, repo
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSuffix(string(out), "\n")
}

func checkHookExit(t *testing.T, dir string, want int, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if want == 0 && err == nil || errors.As(err, &exitErr) && exitErr.ExitCode() == want {
		return
	}
	t.Fatalf("git %v: exit error %v, want status %d\n%s", args, err, want, out)
}

func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func testHooksDir(t *testing.T) string {
	t.Helper()
	dir, err := managedGitHooksDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestGitHooksInstallAndUninstall(t *testing.T) {
	_, repo := isolatedGit(t)
	t.Chdir(repo)
	runGit(t, repo, "config", "--global", "user.name", "Unrelated Global Setting")
	// The installer must not read this malformed repository include, even when
	// launched from the repository and with GIT_DIR set by a parent hook.
	localConfig := filepath.Join(repo, ".git", "config")
	runGit(t, repo, "config", "--local", "include.path", "bad-config")
	writeTestFile(t, filepath.Join(repo, ".git", "bad-config"), "[invalid", 0o644)
	t.Setenv("GIT_DIR", filepath.Join(repo, ".git"))
	t.Setenv("GIT_CONFIG", localConfig)
	before := fileBytes(t, localConfig)
	for i := 0; i < 2; i++ {
		if err := Install(InstallOptions{SkipQoder: true}); err != nil {
			t.Fatal(err)
		}
		global := fileBytes(t, os.Getenv("GIT_CONFIG_GLOBAL"))
		if bytes.Count(global, []byte("hooksPath")) != 1 || !bytes.Contains(global, []byte(testHooksDir(t))) {
			t.Fatalf("global config after install %d: %s", i+1, global)
		}
	}
	for i := 0; i < 2; i++ {
		if err := Uninstall(); err != nil {
			t.Fatal(err)
		}
		global := fileBytes(t, os.Getenv("GIT_CONFIG_GLOBAL"))
		if bytes.Contains(global, []byte("hooksPath")) || !bytes.Contains(global, []byte("Unrelated Global Setting")) {
			t.Fatalf("global config after uninstall %d: %s", i+1, global)
		}
	}
	if after := fileBytes(t, localConfig); !bytes.Equal(before, after) {
		t.Fatalf("local Git config changed to %s", after)
	}
}

func TestGitHooksRefuseExistingGlobalConfig(t *testing.T) {
	for _, tc := range []struct {
		name, config, diagnostic string
	}{
		{"absolute", "[core]\n hooksPath = /existing/hooks\n", "core.hooksPath"},
		{"relative", "[core]\n hooksPath = .husky/_\n", "core.hooksPath"},
		{"disabled", "[core]\n hooksPath = /dev/null\n", "core.hooksPath"},
		{"empty", "[core]\n hooksPath = \"\"\n", "core.hooksPath"},
		{"multiple", "[core]\n hooksPath = /first\n hooksPath = /second\n", "core.hooksPath"},
		{"included", "[include]\n path = extra\n", "core.hooksPath"},
		{"conditional", "[includeIf \"gitdir:/unrelated/**\"]\n path = extra\n", "conditional"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := isolatedGit(t)
			global := os.Getenv("GIT_CONFIG_GLOBAL")
			writeTestFile(t, global, tc.config, 0o644)
			const extra = "[core]\n hooksPath = /included/hooks\n"
			writeTestFile(t, filepath.Join(root, "extra"), extra, 0o644)
			for i := 0; i < 2; i++ {
				if err := Install(InstallOptions{SkipQoder: true}); err == nil || !strings.Contains(err.Error(), tc.diagnostic) || !strings.Contains(err.Error(), "--skip-git") {
					t.Fatalf("expected actionable refusal, got %v", err)
				}
			}
			if err := Uninstall(); err != nil {
				t.Fatal(err)
			}
			if got := string(fileBytes(t, global)); got != tc.config {
				t.Fatalf("global config changed: %q", got)
			}
			if got := string(fileBytes(t, filepath.Join(root, "extra"))); got != extra {
				t.Fatalf("included config changed: %q", got)
			}
			if _, err := os.Stat(testHooksDir(t)); !os.IsNotExist(err) {
				t.Fatalf("managed hook directory created despite refusal, stat: %v", err)
			}
		})
	}
}

func TestGitHooksRefuseSystemConfig(t *testing.T) {
	root, _ := isolatedGit(t)
	system := filepath.Join(root, "system-gitconfig")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "0")
	t.Setenv("GIT_CONFIG_SYSTEM", system)
	const original = "[core]\n hooksPath = /system/hooks\n"
	writeTestFile(t, system, original, 0o644)
	if err := Install(InstallOptions{SkipQoder: true}); err == nil || !strings.Contains(err.Error(), "system core.hooksPath") {
		t.Fatalf("expected system configuration refusal, got %v", err)
	}
	if got := string(fileBytes(t, system)); got != original {
		t.Fatalf("system Git config changed: %s", got)
	}
	if _, err := os.Stat(os.Getenv("GIT_CONFIG_GLOBAL")); !os.IsNotExist(err) {
		t.Fatalf("global file was created despite refusal, stat: %v", err)
	}
}

func TestSystemHooksPointingAtManagedDir(t *testing.T) {
	root, _ := isolatedGit(t)
	dir := testHooksDir(t)
	if err := installGitHooks(dir, "/unused"); err != nil {
		t.Fatal(err)
	}
	system := filepath.Join(root, "system-gitconfig")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "0")
	t.Setenv("GIT_CONFIG_SYSTEM", system)
	original := "[core]\n hooksPath = " + dir + "\n"
	writeTestFile(t, system, original, 0600)
	if err := Install(InstallOptions{SkipQoder: true}); err == nil || !strings.Contains(err.Error(), "system core.hooksPath") {
		t.Fatalf("expected system configuration refusal, got %v", err)
	}
	if removed, err := uninstallGitHooks(dir); removed || err != nil {
		t.Fatalf("unexpected system config removal: %v, %v", removed, err)
	}
	if got := string(fileBytes(t, system)); got != original {
		t.Fatalf("system config changed: %q", got)
	}
}

func TestGitHooksUpgradeLegacyInstallation(t *testing.T) {
	_, repo := isolatedGit(t)
	dir := testHooksDir(t)
	legacy := filepath.Join(dir, "post-commit")
	writeTestFile(t, legacy, "#!/bin/sh\n# Managed by qoder-codecount (chained with repo-local .git/hooks/post-commit)\nexit 0\n", 0o755)
	runGit(t, repo, "config", "--global", "core.hooksPath", dir)
	if err := Install(InstallOptions{SkipQoder: true}); err != nil {
		t.Fatal(err)
	}
	if got := string(fileBytes(t, legacy)); !strings.HasPrefix(got, managedHookHeader) {
		t.Fatalf("legacy hook not upgraded: %s", got)
	}
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	checkHookExit(t, repo, 1, "config", "--global", "--get", "core.hooksPath")
}

func TestUpgradeEquivalentHooksPath(t *testing.T) {
	root, repo := isolatedGit(t)
	dir := testHooksDir(t)
	writeTestFile(t, filepath.Join(dir, "post-commit"), "#!/bin/sh\n# Managed by qoder-codecount (chained with repo-local .git/hooks/post-commit)\nexit 0\n", 0755)
	var alias string
	if runtime.GOOS == "windows" {
		alias = filepath.FromSlash(dir)
		if strings.HasPrefix(alias, strings.ToUpper(alias[:1])) {
			alias = strings.ToLower(alias[:1]) + alias[1:]
		} else {
			alias = strings.ToUpper(alias[:1]) + alias[1:]
		}
	} else {
		alias = filepath.Join(root, "home-alias")
		if err := os.Symlink(filepath.Dir(dir), alias); err != nil {
			t.Fatal(err)
		}
		alias = filepath.Join(alias, "git-hooks")
	}
	runGit(t, repo, "config", "--global", "core.hooksPath", alias)
	for i := 0; i < 2; i++ {
		if err := Install(InstallOptions{SkipQoder: true}); err != nil {
			t.Fatal(err)
		}
		if got := runGit(t, repo, "config", "--global", "--get-all", "core.hooksPath"); got != alias {
			t.Fatalf("unexpected value: %q", got)
		}
	}
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	checkHookExit(t, repo, 1, "config", "--global", "--get", "core.hooksPath")
}

func TestConditionalProfileHooks(t *testing.T) {
	root, _ := isolatedGit(t)
	global := os.Getenv("GIT_CONFIG_GLOBAL")
	writeTestFile(t, global, "[includeIf \"gitdir:/work/**\"]\n path = ~/profiles/work\n", 0644)
	profile := filepath.Join(root, "profiles", "work")
	writeTestFile(t, profile, "[include]\n path = identity\n", 0644)
	identity := filepath.Join(root, "profiles", "identity")
	writeTestFile(t, identity, "[user]\n email = demo@example.invalid\n", 0644)
	if err := Install(InstallOptions{SkipQoder: true}); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	for _, config := range []string{"[core]\n hooksPath = elsewhere\n", "[include]\n path = work\n", "[broken"} {
		writeTestFile(t, identity, config, 0644)
		before := fileBytes(t, global)
		if err := Install(InstallOptions{SkipQoder: true}); err == nil || !strings.Contains(err.Error(), "--skip-git") {
			t.Fatalf("expected safe refusal: %v", err)
		}
		if !bytes.Equal(before, fileBytes(t, global)) {
			t.Fatal("changed user config")
		}
	}
}

func TestGitHooksUninstallPreservesReplacement(t *testing.T) {
	_, repo := isolatedGit(t)
	if err := Install(InstallOptions{SkipQoder: true}); err != nil {
		t.Fatal(err)
	}
	const replacement = " ./custom hooks "
	runGit(t, repo, "config", "--global", "core.hooksPath", replacement)
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	if got := runGit(t, repo, "config", "--global", "--get", "core.hooksPath"); got != replacement {
		t.Fatalf("replacement changed to %q", got)
	}
}

func TestGitHooksForwardInLinkedWorktree(t *testing.T) {
	root, repo := isolatedGit(t)
	runGit(t, repo, "commit", "--allow-empty", "-qm", "initial")
	worktree := filepath.Join(root, "linked worktree")
	runGit(t, repo, "worktree", "add", "-qb", "linked", worktree)
	hookDir := filepath.Join(repo, ".git", "hooks")
	writeTestFile(t, filepath.Join(hookDir, "pre-commit"), "#!/bin/sh\nexit 37\n", 0o755)
	writeTestFile(t, filepath.Join(hookDir, "commit-msg"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > commit-args\nexit 42\n", 0o755)
	writeTestFile(t, filepath.Join(hookDir, "pre-push"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > push-args\ncat > push-refs\nexit 43\n", 0o755)
	if err := configureGitHooks(testHooksDir(t), filepath.ToSlash(filepath.Join(root, "no tracker"))); err != nil {
		t.Fatal(err)
	}
	checkHookExit(t, worktree, 37, "hook", "run", "pre-commit")
	checkHookExit(t, worktree, 42, "hook", "run", "commit-msg", "--", "message with spaces", "", "literal $foo")
	if got := string(fileBytes(t, filepath.Join(worktree, "commit-args"))); got != "message with spaces\n\nliteral $foo\n" {
		t.Fatalf("commit-msg arguments: %q", got)
	}
	remote := filepath.Join(root, "remote repository.git")
	runGit(t, root, "init", "--bare", "--quiet", "--template=", remote)
	runGit(t, worktree, "remote", "add", "test-remote", filepath.ToSlash(remote))
	checkHookExit(t, worktree, 1, "push", "test-remote", "HEAD:refs/heads/exported")
	if got := string(fileBytes(t, filepath.Join(worktree, "push-args"))); got != "test-remote\n"+filepath.ToSlash(remote)+"\n" {
		t.Fatalf("pre-push arguments: %q", got)
	}
	hash := runGit(t, worktree, "rev-parse", "HEAD")
	if got := string(fileBytes(t, filepath.Join(worktree, "push-refs"))); got != "HEAD "+hash+" refs/heads/exported "+strings.Repeat("0", len(hash))+"\n" {
		t.Fatalf("pre-push stdin: %q", got)
	}
	// Git, not the dispatcher, controls explicit per-repository hook lookup.
	writeTestFile(t, filepath.Join(worktree, "custom hooks", "pre-commit"), "#!/bin/sh\nexit 44\n", 0o755)
	runGit(t, worktree, "config", "core.hooksPath", "custom hooks")
	checkHookExit(t, worktree, 44, "hook", "run", "pre-commit")
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	checkHookExit(t, worktree, 44, "hook", "run", "pre-commit")
}

func TestPostRewriteForwardsStdinWithoutModification(t *testing.T) {
	root, repo := isolatedGit(t)
	tracker := filepath.Join(root, "tracking ' client $test")
	writeTestFile(t, tracker, "#!/bin/sh\nprintf '%s\\n' \"$@\" > tracker-args\ncat > tracker-input\nexit 56\n", 0o755)
	localHook := filepath.Join(repo, ".git", "hooks", "post-rewrite")
	writeTestFile(t, localHook, "#!/bin/sh\nprintf '%s\\n' \"$@\" > local-args\ncat > local-input\n", 0o755)
	if err := configureGitHooks(testHooksDir(t), filepath.ToSlash(tracker)); err != nil {
		t.Fatal(err)
	}
	stdin := filepath.Join(root, "stdin")
	for _, input := range []string{"", "no final newline", "abc\x00def\n\n"} {
		writeTestFile(t, stdin, input, 0o644)
		checkHookExit(t, repo, 0, "hook", "run", "--to-stdin="+stdin, "post-rewrite", "--", "rebase", "test argument")
		for _, dest := range []string{"local-input", "tracker-input"} {
			if got := string(fileBytes(t, filepath.Join(repo, dest))); got != input {
				t.Fatalf("%s: got %q, want %q", dest, got, input)
			}
		}
	}
	if got := string(fileBytes(t, filepath.Join(repo, "local-args"))); got != "rebase\ntest argument\n" {
		t.Fatalf("local post-rewrite arguments: %q", got)
	}
	if got := string(fileBytes(t, filepath.Join(repo, "tracker-args"))); got != "git-hook\npost-rewrite\nrebase\ntest argument\n" {
		t.Fatalf("tracker arguments: %q", got)
	}
	writeTestFile(t, localHook, "#!/bin/sh\nexit 55\n", 0o755)
	checkHookExit(t, repo, 55, "hook", "run", "--to-stdin="+stdin, "post-rewrite", "--", "amend")
	if got := string(fileBytes(t, filepath.Join(repo, "tracker-args"))); got != "git-hook\npost-rewrite\nrebase\ntest argument\n" {
		t.Fatalf("tracker unexpectedly ran after a failing original hook: %q", got)
	}
}

func TestGitHooksDoNotOverwriteUnmanagedFiles(t *testing.T) {
	_, repo := isolatedGit(t)
	dir := testHooksDir(t)
	const script = "#!/bin/sh\nexit 93\n"
	path := filepath.Join(dir, "pre-push")
	writeTestFile(t, path, script, 0o755)
	if err := Install(InstallOptions{SkipQoder: true}); err == nil || !strings.Contains(err.Error(), "unmanaged Git hook") {
		t.Fatalf("expected unmanaged-file refusal, got %v", err)
	}
	if got := string(fileBytes(t, path)); got != script {
		t.Fatalf("existing hook changed: %s", got)
	}
	checkHookExit(t, repo, 1, "config", "--global", "--get", "core.hooksPath")
}

// Use the installed Git for actual file IO, but reject options unavailable in
// Git 2.17. Exercise XDG and ~/.gitconfig together, including regex characters.
func TestOlderGitConfigLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	root, repo := isolatedGit(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	bin := filepath.Join(root, "bin")
	writeTestFile(t, filepath.Join(bin, "git"), `#!/bin/sh
if [ "$1" = "version" ] || [ "$1" = "--version" ]; then
  echo "git version ${TEST_GIT_VERSION:-2.17.1}"
  exit 0
fi
for arg do
 case "$arg" in
 --show-scope|--fixed-value|--type=*) echo "error: unknown option '$arg'" >&2; exit 129 ;;
 esac
done
exec "$REAL_GIT" "$@"
`, 0755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("QODER_CODECOUNT_HOME", filepath.Join(root, "dir.[qa](1)+ $"))
	if err := os.Unsetenv("GIT_CONFIG_GLOBAL"); err != nil {
		t.Fatal(err)
	}
	xdg := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "git", "config")
	writeTestFile(t, xdg, "[includeIf \"gitdir:/inactive/\"]\n path = profile\n", 0600)
	profile := filepath.Join(filepath.Dir(xdg), "profile")
	writeTestFile(t, profile, "[user]\n name = Dev\n", 0600)
	if err := Install(InstallOptions{SkipQoder: true}); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, ".gitconfig")
	writeTestFile(t, home, "[user]\n email = dev@example.invalid\n", 0600)
	if err := Install(InstallOptions{SkipQoder: true}); err != nil {
		t.Fatal(err)
	}
	if got := runGit(t, repo, "config", "--get-all", "core.hooksPath"); got != testHooksDir(t) {
		t.Fatalf("unexpected hook setting %q", got)
	}
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	checkHookExit(t, repo, 1, "config", "--get", "core.hooksPath")
	if got := runGit(t, repo, "config", "--global", "user.email"); got != "dev@example.invalid" {
		t.Fatal(got)
	}
	writeTestFile(t, profile, "[core]\n hooksPath = /existing/hooks\n", 0600)
	if err := Install(InstallOptions{SkipQoder: true}); err == nil || !strings.Contains(err.Error(), "conditional") {
		t.Fatalf("lost includeIf protection: %v", err)
	}
	t.Setenv("TEST_GIT_VERSION", "1.8.3.1")
	if err := Install(InstallOptions{SkipQoder: true}); err == nil || !strings.Contains(err.Error(), "2.9") {
		t.Fatalf("missing hooksPath version diagnostic: %v", err)
	}
}

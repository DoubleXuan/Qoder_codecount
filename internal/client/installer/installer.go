package installer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"qoder-codecount/internal/client/config"
	"qoder-codecount/internal/client/dsh"
)

// InstallOptions controls the zero-touch client installation.
type InstallOptions struct {
	ServerURL     string
	APIToken      string
	EmployeeID    string
	VSIXPath      string
	DSHPluginPath string
	DSHProfile    string
	SkipGit       bool
	SkipQoder     bool
	SkipDSH       bool
}

// Install configures Qoder CN / Qoder CN CLI hooks, global chained Git hooks, and optional IDE .vsix extension.
func Install(opts InstallOptions) error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}
	// Use forward slashes in shell scripts & JSON so Windows Git Bash / POSIX shells work seamlessly.
	exePosix := filepath.ToSlash(exePath)

	// Refuse incompatible Git settings before changing client or IDE configuration.
	var hooksDir string
	if !opts.SkipGit {
		if err := checkHooksGitVersion(); err != nil {
			return fmt.Errorf("install Git hooks: %w", err)
		}
		hooksDir, err = managedGitHooksDir()
		if err != nil {
			return err
		}
		if _, err := checkGitHooksConfig(hooksDir); err != nil {
			return fmt.Errorf("install Git hooks: %w", err)
		}
	}

	// 1. Save client config (auto-upgrade legacy v0.1.0 0.35 threshold to 0.50)
	cfg, _ := config.Load()
	if cfg.SimilarityThreshold == 0.35 {
		cfg.SimilarityThreshold = 0.50
	}
	if opts.ServerURL != "" {
		cfg.ServerURL = strings.TrimRight(opts.ServerURL, "/")
	}
	if opts.APIToken != "" {
		cfg.APIToken = opts.APIToken
	}
	if opts.EmployeeID != "" {
		cfg.EmployeeID = opts.EmployeeID
	}
	if err := config.Save(cfg); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	fmt.Printf("[OK] Saved client config\n")

	// 2. Configure Qoder IDE / Qoder CN CLI hooks (use forward slashes so both Windows Git Bash and cmd.exe work)
	if !opts.SkipQoder {
		paths, err := config.QoderSettingsPaths()
		if err != nil {
			return err
		}
		for _, p := range paths {
			if err := injectQoderHooks(p, exePosix); err != nil {
				return fmt.Errorf("configure Qoder settings %s: %w", p, err)
			}
			fmt.Printf("[OK] Configured Qoder hooks in %s\n", p)
		}
	}

	// 3. Configure global chained Git hooks
	if !opts.SkipGit {
		if err := configureGitHooks(hooksDir, exePosix); err != nil {
			return fmt.Errorf("install Git hooks: %w", err)
		}
		fmt.Printf("[OK] Configured global chained Git hooks at %s\n", hooksDir)
		fmt.Println("[INFO] push-to-checkout, proc-receive and custom hook names are not forwarded; in affected repositories set core.hooksPath locally to the absolute path of their hooks directory.")
	}

	// 4. Optional IDE .vsix extension install
	vsix := opts.VSIXPath
	if vsix == "" {
		// Auto-discover adjacent .vsix file if distributed in a bundle
		candidate := filepath.Join(filepath.Dir(exePath), "qoder-codecount-ide.vsix")
		if _, err := os.Stat(candidate); err == nil {
			vsix = candidate
		}
	}
	if vsix != "" {
		if err := installVSIX(vsix); err != nil {
			fmt.Printf("[WARN] Could not auto-install VSIX (%v). You can install %s manually in Qoder CN IDE.\n", err, vsix)
		} else {
			fmt.Printf("[OK] Installed Qoder CN IDE completion extension from %s\n", vsix)
		}
	}

	// 5. Optional DeepSeek Harness (dsh) plugin registration (opt-in / auto-detected only when dsh profiles exist)
	if !opts.SkipDSH {
		dshPlugin := strings.TrimSpace(opts.DSHPluginPath)
		explicit := dshPlugin != "" || strings.TrimSpace(opts.DSHProfile) != ""
		if dshPlugin == "" {
			dshPlugin = dsh.DiscoverPluginPath(exePath)
		}
		if dshPlugin != "" {
			st, _ := dsh.Inspect()
			if explicit || len(st.Profiles) > 0 {
				updated, err := dsh.Install(dsh.InstallOptions{
					PluginPath: dshPlugin,
					CLIPath:    exePosix,
					Profile:    opts.DSHProfile,
				})
				if err != nil {
					if explicit {
						return fmt.Errorf("configure DeepSeek Harness: %w", err)
					}
					fmt.Printf("[WARN] Could not auto-configure DeepSeek Harness (%v).\n", err)
				} else {
					for _, p := range updated {
						fmt.Printf("[OK] Configured DeepSeek Harness plugin in %s\n", p)
					}
				}
			}
		} else if explicit {
			return fmt.Errorf("configure DeepSeek Harness: dsh-plugin directory not found (pass --dsh-plugin <PATH>)")
		}
	}

	return nil
}

// Uninstall cleanly removes qoder-codecount hooks from Qoder settings and unsets global core.hooksPath if managed by us.
func Uninstall() error {
	paths, err := config.QoderSettingsPaths()
	if err == nil {
		for _, p := range paths {
			if err := removeQoderHooks(p); err == nil {
				fmt.Printf("[OK] Removed Qoder hooks from %s\n", p)
			}
		}
	}

	hooksDir, err := managedGitHooksDir()
	if err != nil {
		return err
	}
	removed, err := uninstallGitHooks(hooksDir)
	if err != nil {
		return fmt.Errorf("uninstall Git hooks: %w", err)
	}
	if removed {
		fmt.Printf("[OK] Removed managed global Git core.hooksPath\n")
	}

	if dshRemoved, err := dsh.Uninstall(); err == nil {
		for _, p := range dshRemoved {
			fmt.Printf("[OK] Removed DeepSeek Harness plugin from %s\n", p)
		}
	}
	return nil
}

func injectQoderHooks(settingsPath, exeNative string) error {
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		return err
	}

	root := make(map[string]any)
	if data, err := os.ReadFile(settingsPath); err == nil && len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &root); err != nil {
			return fmt.Errorf("invalid JSON in %s: %w", settingsPath, err)
		}
	}

	hooksMap, ok := root["hooks"].(map[string]any)
	if !ok || hooksMap == nil {
		hooksMap = make(map[string]any)
	}

	// Omit "matcher" per official Qoder Hook specification ("If omitted, it applies to all occurrences of that event").
	// This avoids glob ("*") vs regex (".*") incompatibilities across Qoder IDE and Qoder CLI versions,
	// and catches Qoder IDE's native `search_replace` tool as well as all turn-level edits via UserPromptSubmit + Stop.
	promptCmd := fmt.Sprintf(`"%s" hook prompt-submit`, exeNative)
	preCmd := fmt.Sprintf(`"%s" hook pre-tool`, exeNative)
	postCmd := fmt.Sprintf(`"%s" hook post-tool`, exeNative)
	stopCmd := fmt.Sprintf(`"%s" hook stop`, exeNative)

	hooksMap["UserPromptSubmit"] = upsertHookEntry(hooksMap["UserPromptSubmit"], "", promptCmd)
	hooksMap["PreToolUse"] = upsertHookEntry(hooksMap["PreToolUse"], "", preCmd)
	hooksMap["PostToolUse"] = upsertHookEntry(hooksMap["PostToolUse"], "", postCmd)
	hooksMap["Stop"] = upsertHookEntry(hooksMap["Stop"], "", stopCmd)
	root["hooks"] = hooksMap

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(settingsPath, append(out, '\n'), 0o644)
}

func upsertHookEntry(existing any, matcher, command string) []any {
	list := filterOutCodecountHooks(existing)
	// Always write `"matcher": ""` (explicit empty string):
	// - Satisfies strict JSON schemas requiring a string `matcher` key
	// - Matches all tools in regex engines (`new RegExp("")`), glob/wildcard engines (`!matcher`), and Qoder's official spec.
	entry := map[string]any{
		"matcher": matcher,
		"hooks": []any{
			map[string]any{
				"type":    "command",
				"command": command,
			},
		},
	}
	return append(list, entry)
}

func removeQoderHooks(settingsPath string) error {
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		return err
	}
	root := make(map[string]any)
	if err := json.Unmarshal(data, &root); err != nil {
		return err
	}
	hooksMap, ok := root["hooks"].(map[string]any)
	if !ok {
		return nil
	}
	for _, key := range []string{"UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop"} {
		if _, exists := hooksMap[key]; exists {
			hooksMap[key] = filterOutCodecountHooks(hooksMap[key])
		}
	}
	root["hooks"] = hooksMap
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(settingsPath, append(out, '\n'), 0o644)
}

// filterOutCodecountHooks removes only qoder-codecount command entries from inner `hooks` arrays,
// preserving any user-configured sibling hooks that happen to share the same matcher group (#12).
func filterOutCodecountHooks(existing any) []any {
	arr, ok := existing.([]any)
	if !ok {
		return []any{}
	}
	out := make([]any, 0, len(arr))
	for _, item := range arr {
		group, isMap := item.(map[string]any)
		if !isMap {
			if !containsCodecountHook(item) {
				out = append(out, item)
			}
			continue
		}
		inner, hasInner := group["hooks"].([]any)
		if !hasInner {
			if !containsCodecountHook(group) {
				out = append(out, group)
			}
			continue
		}
		var kept []any
		removedAny := false
		for _, h := range inner {
			if containsCodecountHook(h) {
				removedAny = true
			} else {
				kept = append(kept, h)
			}
		}
		if len(kept) > 0 {
			cp := make(map[string]any, len(group))
			for k, v := range group {
				cp[k] = v
			}
			cp["hooks"] = kept
			out = append(out, cp)
		} else if !removedAny {
			// Empty inner hooks group authored by the user, not ours
			out = append(out, group)
		}
	}
	return out
}

func containsCodecountHook(item any) bool {
	var cmd string
	switch v := item.(type) {
	case map[string]any:
		s, ok := v["command"].(string)
		if !ok {
			return false
		}
		cmd = s
	case string:
		cmd = v
	default:
		return false
	}
	exeToken, rest := splitFirstCommandToken(cmd)
	if exeToken == "" {
		return false
	}
	normalizedExe := strings.ReplaceAll(exeToken, `\`, "/")
	base := strings.ToLower(filepath.Base(normalizedExe))
	if idx := strings.LastIndexByte(normalizedExe, '/'); idx >= 0 {
		base = strings.ToLower(normalizedExe[idx+1:])
	}
	isCodecountBin := base == "qoder-codecount" ||
		base == "qoder-codecount.exe" ||
		strings.HasPrefix(base, "qoder-codecount-")
	if !isCodecountBin {
		return false
	}
	args := strings.Fields(rest)
	return len(args) >= 1 && args[0] == "hook"
}

func splitFirstCommandToken(cmd string) (first, rest string) {
	s := strings.TrimSpace(cmd)
	if s == "" {
		return "", ""
	}
	if s[0] == '"' || s[0] == '\'' {
		quote := s[0]
		end := strings.IndexByte(s[1:], quote)
		if end < 0 {
			return s[1:], ""
		}
		return s[1 : 1+end], strings.TrimSpace(s[2+end:])
	}
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			return s[:i], strings.TrimSpace(s[i+1:])
		}
	}
	return s, ""
}

func managedGitHooksDir() (string, error) {
	dir, err := config.GitHooksDir()
	if err != nil {
		return "", err
	}
	// A relative core.hooksPath is resolved afresh by Git in each repository.
	dir, err = filepath.Abs(dir)
	return filepath.ToSlash(dir), err
}

func checkHooksGitVersion() error {
	out, err := exec.Command("git", "--version").Output()
	if err != nil {
		return fmt.Errorf("git --version: %w", err)
	}
	version := strings.TrimSpace(string(out))
	var major, minor int
	if _, err := fmt.Sscanf(version, "git version %d.%d", &major, &minor); err != nil {
		return fmt.Errorf("cannot determine Git version from %q", version)
	}
	if major < 2 || (major == 2 && minor < 9) {
		return fmt.Errorf("%s lacks core.hooksPath support; please upgrade to Git 2.9 or later", version)
	}
	return nil
}

func gitConfig(args ...string) ([]byte, error) {
	return runGitConfig(false, args...)
}

// Disable repository discovery, even when the installer was started inside a
// worktree. In particular, a local include must not be read as global config.
func runGitConfig(globalOnly bool, args ...string) ([]byte, error) {
	noRepository, err := os.MkdirTemp("", "qoder-codecount-no-repo-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(noRepository)
	cmd := exec.Command("git", append([]string{"--git-dir=" + filepath.ToSlash(noRepository), "config"}, args...)...)
	cmd.Env = []string{}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "GIT_CONFIG", "GIT_COMMON_DIR", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS":
			// Do not treat inherited repository or command config as persistent user config.
		default:
			cmd.Env = append(cmd.Env, entry)
		}
	}
	if globalOnly {
		// Read both global files without system config. Git's --global
		// reads only the preferred file when ~/.gitconfig and XDG coexist.
		cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1")
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}
	return nil, fmt.Errorf("git config: %w: %s", err, strings.TrimSpace(stderr.String()))
}

// Use the filesystem's own case and separator rules. In particular, a relative
// hooksPath is repository-relative and must never match the installer's cwd.
func sameHooksDir(value, dir string) bool {
	if value == dir {
		return true
	}
	if rel, ok := strings.CutPrefix(filepath.ToSlash(value), "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		value = filepath.Join(home, rel)
	}
	if !filepath.IsAbs(value) {
		return false
	}
	a, err := os.Stat(value)
	if err != nil || !a.IsDir() {
		return false
	}
	b, err := os.Stat(dir)
	return err == nil && os.SameFile(a, b)
}

type configEntry struct {
	file, value string
}

// Older Git provides --show-origin without scope. With -z the output is
// a sequence of NUL-delimited origin/value pairs, even for paths with spaces.
func configEntries(globalOnly bool, args ...string) ([]configEntry, error) {
	opts := []string{"--no-includes", "--null", "--show-origin"}
	out, err := runGitConfig(globalOnly, append(opts, args...)...)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return nil, nil // No matching key.
	}
	if err != nil {
		return nil, err
	}
	var entries []configEntry
	for rest := string(out); rest != ""; {
		origin, tail, ok := strings.Cut(rest, "\x00")
		file, isFile := strings.CutPrefix(origin, "file:")
		value, next, complete := strings.Cut(tail, "\x00")
		if !ok || !isFile || file == "" || !complete {
			return nil, fmt.Errorf("unexpected Git configuration source %q", origin)
		}
		entries = append(entries, configEntry{file, value})
		rest = next
	}
	return entries, nil
}

// Find the unexpanded value written directly in a user file, never an include.
func managedHooksConfigFile(hooksDir string) (file, original string, err error) {
	entries, err := configEntries(true, "--get-all", "core.hooksPath")
	if err != nil {
		return "", "", err
	}
	for _, entry := range entries {
		if sameHooksDir(entry.value, hooksDir) {
			if file != "" {
				return "", "", fmt.Errorf("cannot identify a single global config file for core.hooksPath %q", hooksDir)
			}
			file, original = entry.file, entry.value
		}
	}
	return file, original, nil
}

// A custom path has different semantics from .git/hooks (it may be relative,
// point to /dev/null, or dispatch arbitrarily named hooks). Refuse to replace it
// rather than guessing how to chain it or risking loss of a backup on reinstall.
func checkGitHooksConfig(hooksDir string) (bool, error) {
	installed, err := scanHooksConfig(hooksDir, "", 0, make(map[string]bool))
	if err != nil {
		return false, fmt.Errorf("%w; use --skip-git to leave Git hooks unchanged", err)
	}
	if installed && !hasManagedGitHooks(hooksDir) {
		return false, fmt.Errorf("global core.hooksPath %q is not a directly configured qoder-codecount installation; use --skip-git to keep it", hooksDir)
	}
	return installed, nil
}

// Git only follows active includeIf branches. Inspect each file separately so
// an inactive work profile can't lose its hooks when we add the global value.
// Git handles quoting and ~ expansion; relative includes use the declaring file.
func scanHooksConfig(hooksDir, file string, depth int, visiting map[string]bool) (bool, error) {
	args := []string{"--path"}
	if file != "" {
		if depth > 10 || visiting[file] {
			return false, fmt.Errorf("cyclic or too deeply nested Git include %q", file)
		}
		info, err := os.Stat(file)
		if os.IsNotExist(err) {
			return false, nil
		} // Git ignores missing includes.
		if err != nil {
			return false, err
		}
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("not a regular Git config file: %q", file)
		}
		visiting[file] = true
		defer delete(visiting, file)
		args = append(args, "--file", file)
	}
	entries, err := configEntries(false, append(args, "--get-regexp", `^(core\.hookspath|include\.path|includeif\..*\.path)$`)...)
	if err != nil {
		return false, err
	}
	installed := false
	var global []configEntry
	for _, entry := range entries {
		origin := entry.file
		key, value, _ := strings.Cut(entry.value, "\n")
		if key == "core.hookspath" {
			scope := "included"
			if depth == 0 {
				// Compare origins with a user-only read to protect system hooks
				// even when they point at our own dispatcher directory.
				if global == nil {
					global, err = configEntries(true, "--get-all", "core.hooksPath")
					if err != nil {
						return false, err
					}
				}
				scope = "system"
				for _, candidate := range global {
					if candidate.file == origin {
						scope = "global"
						break
					}
				}
			}
			if sameHooksDir(value, hooksDir) {
				if depth > 0 && hasManagedGitHooks(hooksDir) {
					continue
				}
				if depth == 0 && scope == "global" && !installed {
					installed = true
					continue
				}
			}
			return false, fmt.Errorf("existing %s core.hooksPath %q in %s was not changed", scope, value, origin)
		}
		if value == "" {
			return false, fmt.Errorf("empty Git include in %s", origin)
		}
		if !filepath.IsAbs(value) {
			value = filepath.Join(filepath.Dir(origin), value)
		}
		if _, err := scanHooksConfig(hooksDir, value, depth+1, visiting); err != nil {
			if strings.HasPrefix(key, "includeif.") {
				return false, fmt.Errorf("conditional include %s: %w", value, err)
			}
			return false, err
		}
	}
	return installed, nil
}

func configureGitHooks(hooksDir, exePosix string) error {
	installed, err := checkGitHooksConfig(hooksDir)
	if err != nil {
		return err
	}
	if err := installGitHooks(hooksDir, exePosix); err != nil || installed {
		return err
	}
	// Never replace a concurrent user edit. If an edit slipped in after the
	// check, remove only the value we added and report the conflict.
	if _, err := gitConfig("--global", "--no-includes", "--add", "core.hooksPath", hooksDir); err != nil {
		return err
	}
	if installed, err := checkGitHooksConfig(hooksDir); err != nil || !installed {
		_, rollbackErr := uninstallGitHooks(hooksDir)
		return errors.Join(fmt.Errorf("global core.hooksPath changed during install"), err, rollbackErr)
	}
	return nil
}

func uninstallGitHooks(hooksDir string) (bool, error) {
	file, original, err := managedHooksConfigFile(hooksDir)
	if err != nil || file == "" {
		return false, err
	}
	if !hasManagedGitHooks(hooksDir) {
		return false, fmt.Errorf("global core.hooksPath %q was left unchanged: no managed hook files found; check %q", hooksDir, file)
	}
	// An exact value match prevents removing a replacement made by the user.
	pattern := "^" + regexp.QuoteMeta(original) + "$"
	_, err = gitConfig("--file", file, "--no-includes", "--unset", "core.hooksPath", pattern)
	return err == nil, err
}

const managedHookHeader = "#!/bin/sh\n# Managed by qoder-codecount: Git hook dispatcher\n"

func isManagedGitHook(hookName string, script []byte) bool {
	if bytes.HasPrefix(script, []byte(managedHookHeader)) {
		return true
	}
	switch hookName {
	case "prepare-commit-msg", "post-commit", "post-rewrite":
		legacy := "#!/bin/sh\n# Managed by qoder-codecount (chained with repo-local .git/hooks/" + hookName + ")\n"
		return bytes.HasPrefix(script, []byte(legacy))
	}
	return false
}

func hasManagedGitHooks(hooksDir string) bool {
	st, err := os.Lstat(hooksDir)
	if err != nil || !st.IsDir() {
		return false
	}
	for _, hookName := range []string{"prepare-commit-msg", "post-commit", "post-rewrite"} {
		path := filepath.Join(hooksDir, hookName)
		if st, err := os.Lstat(path); err == nil && st.Mode().IsRegular() {
			if script, err := os.ReadFile(path); err == nil && isManagedGitHook(hookName, script) {
				return true
			}
		}
	}
	return false
}

// These stock hooks can be forwarded without changing Git's built-in behavior
// when no default hook exists. In particular do not fake the presence of
// push-to-checkout or proc-receive, whose absence is meaningful to receive-pack.
var chainedGitHooks = []string{
	"applypatch-msg", "pre-applypatch", "post-applypatch",
	"pre-commit", "pre-merge-commit", "prepare-commit-msg", "commit-msg", "post-commit",
	"pre-rebase", "post-checkout", "post-merge", "pre-push", "pre-receive", "update",
	"post-receive", "post-update", "reference-transaction", "pre-auto-gc", "post-rewrite",
	"sendemail-validate", "post-index-change", "post-gc",
}

func installGitHooks(hooksDir, exePosix string) error {
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return err
	}
	if st, err := os.Lstat(hooksDir); err != nil {
		return err
	} else if !st.IsDir() {
		return fmt.Errorf("refusing to write Git hooks into non-directory %q", hooksDir)
	}
	for _, hookName := range chainedGitHooks {
		path := filepath.Join(hooksDir, hookName)
		st, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if st.Mode().IsRegular() {
			script, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if isManagedGitHook(hookName, script) {
				continue
			}
		}
		return fmt.Errorf("refusing to overwrite unmanaged Git hook %q", path)
	}
	for _, hookName := range chainedGitHooks {
		if err := writeGitHook(hooksDir, hookName, gitHookScript(hookName, exePosix)); err != nil {
			return fmt.Errorf("write %s: %w", hookName, err)
		}
	}
	return nil
}

func gitHookScript(hookName, exePosix string) string {
	// Fast-path standard working trees without spawning `git rev-parse` on Windows;
	// fall back to `--git-common-dir` for linked worktrees (`commondir` file present) or bare/custom layouts.
	script := managedHookHeader + fmt.Sprintf(`if [ -n "${GIT_DIR:-}" ] && [ -d "$GIT_DIR" ] && [ ! -f "$GIT_DIR/commondir" ]; then
  common_dir="$GIT_DIR"
elif [ -d .git ] && [ ! -f .git/commondir ]; then
  common_dir=.git
else
  common_dir=$(git rev-parse --git-common-dir 2>/dev/null) || exit 0
fi
case "$common_dir" in -*) common_dir="./$common_dir" ;; esac
local_hook="$common_dir/hooks/%s"
# Do not recurse if the repository's default hooks dir points back to us.
if [ ! -f "$local_hook" ] || [ ! -x "$local_hook" ] || [ "$local_hook" -ef "$0" ]; then
  local_hook=
fi
`, hookName)
	// A single-quoted shell word also handles dollar signs, quotes and spaces
	// in the executable path; use POSIX sh syntax for Windows Git Bash.
	tracker := "'" + strings.ReplaceAll(exePosix, "'", "'\\''") + "' git-hook " + hookName + ` "$@"`
	const bestEffort = " >/dev/null 2>&1 || :\n"
	switch hookName {
	case "post-checkout":
		// Git passes 0 for a file restore and 1 for a branch switch.
		return script + `if [ -n "$local_hook" ]; then
  "$local_hook" "$@" || exit $?
fi
[ "${3:-}" = 0 ] || exit 0
` + tracker + bestEffort
	case "prepare-commit-msg", "post-commit":
		return script + `if [ -n "$local_hook" ]; then
  "$local_hook" "$@" || exit $?
fi
` + tracker + bestEffort
	case "post-rewrite":
		return script + `if [ -z "$local_hook" ]; then
  ` + tracker + bestEffort + `  exit 0
fi
# Both hooks need the original bytes, including empty input and trailing newlines.
# If a spool file cannot be created, give the original hook priority.
stdin_file=$(mktemp -- "${TMPDIR:-/tmp}/qoder-codecount-hook.XXXXXXXX") || exec "$local_hook" "$@"
trap 'rm -f -- "$stdin_file"' 0
trap 'exit 1' HUP INT TERM
cat >"$stdin_file" || exit $?
"$local_hook" "$@" <"$stdin_file" || exit $?
` + tracker + ` <"$stdin_file"` + bestEffort
	default:
		return script + `if [ -n "$local_hook" ]; then
  exec "$local_hook" "$@"
fi
exit 0
`
	}
}

func writeGitHook(dir, name, script string) error {
	file, err := os.CreateTemp(dir, ".hook-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.WriteString(script); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Chmod(file.Name(), 0o755); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(dir, name))
}

func installVSIX(vsixPath string) error {
	var candidates []string
	for _, bin := range []string{"qoder-cn", "qoder"} {
		if p, err := exec.LookPath(bin); err == nil {
			candidates = append(candidates, p)
		}
	}

	// Probe common Windows Qoder IDE installation paths (often not on system PATH)
	if localApp := os.Getenv("LOCALAPPDATA"); localApp != "" {
		for _, dir := range []string{"Qoder", "Qoder CN", "QoderCN"} {
			for _, cmdName := range []string{"qoder.cmd", "qoder-cn.cmd"} {
				p := filepath.Join(localApp, "Programs", dir, "bin", cmdName)
				if _, err := os.Stat(p); err == nil {
					candidates = append(candidates, p)
				}
			}
		}
	}
	for _, progDir := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
		if progDir == "" {
			continue
		}
		for _, dir := range []string{"Qoder", "Qoder CN"} {
			p := filepath.Join(progDir, dir, "bin", "qoder.cmd")
			if _, err := os.Stat(p); err == nil {
				candidates = append(candidates, p)
			}
		}
	}

	// Probe Linux Remote SSH server binaries (~/.qoder-server / ~/.lingma-server)
	if home, err := os.UserHomeDir(); err == nil {
		patterns := []string{
			filepath.Join(home, ".qoder-server", "bin", "*", "bin", "qoder-server*"),
			filepath.Join(home, ".qoder-server", "cli", "servers", "*", "server", "bin", "qoder-server*"),
			filepath.Join(home, ".qoder-server", "bin", "*", "bin", "remote-cli", "qoder*"),
			filepath.Join(home, ".qoder-server", "cli", "servers", "*", "server", "bin", "remote-cli", "qoder*"),
			filepath.Join(home, ".lingma-server", "bin", "*", "bin", "*server*"),
		}
		for _, pat := range patterns {
			if matches, err := filepath.Glob(pat); err == nil {
				candidates = append(candidates, matches...)
			}
		}
	}

	installedAny := false
	for _, binPath := range candidates {
		cmd := exec.Command(binPath, "--install-extension", vsixPath, "--force")
		if err := cmd.Run(); err == nil {
			installedAny = true
		}
	}
	if installedAny {
		return nil
	}
	return fmt.Errorf("no Qoder IDE / Remote Server CLI found")
}

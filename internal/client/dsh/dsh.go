// Package dsh manages isolated DeepSeek Harness (dsh) Cordis plugin integration
// without altering Qoder IDE/CLI configuration or core attribution flows.
package dsh

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// PluginID is the Cordis plugin entry identifier written into cordis.patch.yml.
	PluginID = "dsh-fos-codecount"

	blockBegin = "# BEGIN dsh-fos-codecount (managed)"
	blockEnd   = "# END dsh-fos-codecount (managed)"
)

// InstallOptions controls installing the qoder-codecount-dsh Cordis plugin into dsh profiles.
type InstallOptions struct {
	// PluginPath is the local path or package name of the dsh-plugin directory.
	PluginPath string
	// CLIPath is the path to the qoder-codecount executable (defaults to "qoder-codecount").
	CLIPath string
	// Profile restricts installation to a single profile name under $DSH_HOME/profiles/<Profile>.
	// When empty, all existing profiles under $DSH_HOME/profiles/* are updated.
	Profile string
	// ToolPrefix overrides the tool_name prefix sent by the plugin (default "dsh:").
	ToolPrefix string
	// Debug enables plugin diagnostic logging in cordis.patch.yml.
	Debug bool
}

// ProfileStatus summarizes dsh-fos-codecount registration for one DSH profile.
type ProfileStatus struct {
	Name      string
	PatchPath string
	Active    bool
	Managed   bool
	Invalid   bool
}

// Status summarizes DeepSeek Harness detection and plugin status on this machine.
type Status struct {
	HomeDir   string
	HomeFound bool
	Profiles  []ProfileStatus
}

// HomeDir returns the DeepSeek Harness home directory ($DSH_HOME or ~/.dsh).
func HomeDir() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("DSH_HOME")); custom != "" {
		return filepath.Clean(custom), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".dsh"), nil
}

// DiscoverPluginPath searches common locations adjacent to exePath for a local dsh-plugin directory.
func DiscoverPluginPath(exePath string) string {
	if exePath == "" {
		return ""
	}
	exeDir := filepath.Dir(exePath)
	candidates := []string{
		filepath.Join(exeDir, "dsh-plugin"),
		filepath.Join(filepath.Dir(exeDir), "dsh-plugin"),
	}
	for _, dir := range candidates {
		if isPluginDir(dir) {
			return dir
		}
	}
	return ""
}

func isPluginDir(dir string) bool {
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "package.json")); err == nil {
		return true
	}
	return false
}

// ProfilePatchPaths returns all existing cordis.patch.yml paths under $DSH_HOME/profiles/*.
func ProfilePatchPaths() ([]string, error) {
	home, err := HomeDir()
	if err != nil {
		return nil, err
	}
	profilesDir := filepath.Join(home, "profiles")
	entries, err := os.ReadDir(profilesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		paths = append(paths, filepath.Join(profilesDir, entry.Name(), "cordis.patch.yml"))
	}
	sort.Strings(paths)
	return paths, nil
}

// Install writes or updates the managed qoder-codecount-dsh block in target cordis.patch.yml files.
// It preserves all existing YAML comments, formatting, and user-configured plugins.
func Install(opts InstallOptions) ([]string, error) {
	pluginRef := strings.TrimSpace(opts.PluginPath)
	if pluginRef == "" {
		return nil, fmt.Errorf("dsh plugin path is required (pass --plugin /path/to/dsh-plugin)")
	}
	// Resolve relative filesystem paths to absolute POSIX-style paths so Cordis loads them regardless of cwd.
	if looksLikeLocalPath(pluginRef) {
		abs, err := filepath.Abs(pluginRef)
		if err != nil {
			return nil, fmt.Errorf("resolve dsh plugin path: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			abs = resolved
		}
		// DSH loads plugin entries through Node ESM, which does not support
		// directory imports (ERR_UNSUPPORTED_DIR_IMPORT). Resolve a local
		// plugin directory to its package.json main entry file.
		if st, err := os.Stat(abs); err == nil && st.IsDir() {
			entry, err := resolveLocalPluginEntry(abs)
			if err != nil {
				return nil, err
			}
			abs = entry
		}
		pluginRef = filepath.ToSlash(abs)
	}

	cliRef := strings.TrimSpace(opts.CLIPath)
	if cliRef == "" {
		cliRef = "qoder-codecount"
	} else {
		cliRef = filepath.ToSlash(cliRef)
	}

	var targets []string
	if profile := strings.TrimSpace(opts.Profile); profile != "" {
		if strings.ContainsAny(profile, `/\`) || profile == "." || profile == ".." {
			return nil, fmt.Errorf("invalid dsh profile name %q", profile)
		}
		home, err := HomeDir()
		if err != nil {
			return nil, err
		}
		targets = []string{filepath.Join(home, "profiles", profile, "cordis.patch.yml")}
	} else {
		var err error
		targets, err = ProfilePatchPaths()
		if err != nil {
			return nil, err
		}
		if len(targets) == 0 {
			home, _ := HomeDir()
			return nil, fmt.Errorf("no DeepSeek Harness profiles found under %s (pass --profile <name> to create one)", filepath.Join(home, "profiles"))
		}
	}

	block := renderManagedBlock(pluginRef, cliRef, opts.ToolPrefix, opts.Debug)
	updated := make([]string, 0, len(targets))
	for _, patchPath := range targets {
		if err := upsertManagedBlock(patchPath, block); err != nil {
			return updated, fmt.Errorf("update %s: %w", patchPath, err)
		}
		updated = append(updated, patchPath)
	}
	return updated, nil
}

// Uninstall removes the managed qoder-codecount-dsh block from all discovered cordis.patch.yml files.
// Returns the list of patch files that were modified.
func Uninstall() ([]string, error) {
	targets, err := ProfilePatchPaths()
	if err != nil || len(targets) == 0 {
		return nil, err
	}
	var removed []string
	for _, patchPath := range targets {
		changed, err := removeManagedBlock(patchPath)
		if err != nil {
			return removed, fmt.Errorf("clean %s: %w", patchPath, err)
		}
		if changed {
			removed = append(removed, patchPath)
		}
	}
	return removed, nil
}

// Inspect reports whether DeepSeek Harness is present and which profiles have qoder-codecount-dsh enabled.
func Inspect() (Status, error) {
	home, err := HomeDir()
	if err != nil {
		return Status{}, err
	}
	st := Status{HomeDir: home}
	if info, err := os.Stat(home); err == nil && info.IsDir() {
		st.HomeFound = true
	}
	paths, err := ProfilePatchPaths()
	if err != nil {
		return st, err
	}
	for _, p := range paths {
		ps := ProfileStatus{
			Name:      filepath.Base(filepath.Dir(p)),
			PatchPath: p,
		}
		if b, err := os.ReadFile(p); err == nil {
			text := string(b)
			ps.Managed = strings.Contains(text, blockBegin) && strings.Contains(text, blockEnd)
			ps.Invalid = hasMixedFlowList(text)
			ps.Active = (ps.Managed || hasUnmanagedEntry(text)) && !ps.Invalid
		}
		st.Profiles = append(st.Profiles, ps)
	}
	return st, nil
}

func resolveLocalPluginEntry(dir string) (string, error) {
	pkgPath := filepath.Join(dir, "package.json")
	data, err := os.ReadFile(pkgPath)
	if err != nil {
		return "", fmt.Errorf("resolve dsh plugin entry: read %s: %w", pkgPath, err)
	}
	var pkg struct {
		Main string `json:"main"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return "", fmt.Errorf("resolve dsh plugin entry: parse %s: %w", pkgPath, err)
	}
	main := strings.TrimSpace(pkg.Main)
	if main == "" {
		main = "index.js"
	}
	entry := filepath.FromSlash(main)
	if !filepath.IsAbs(entry) {
		entry = filepath.Join(dir, entry)
	}
	entry = filepath.Clean(entry)
	st, err := os.Stat(entry)
	if err != nil {
		return "", fmt.Errorf("resolve dsh plugin entry: %s: %w", entry, err)
	}
	if st.IsDir() {
		return "", fmt.Errorf("resolve dsh plugin entry: %s is a directory", entry)
	}
	return entry, nil
}

func looksLikeLocalPath(p string) bool {
	if strings.HasPrefix(p, ".") || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	if len(p) >= 2 && p[1] == ':' {
		return true
	}
	if _, err := os.Stat(p); err == nil {
		return true
	}
	return false
}

func renderManagedBlock(pluginRef, cliRef, toolPrefix string, debug bool) string {
	var b strings.Builder
	b.WriteString(blockBegin)
	b.WriteString("\n")
	b.WriteString("- insert:\n")
	b.WriteString("    - id: ")
	b.WriteString(PluginID)
	b.WriteString("\n")
	b.WriteString("      name: ")
	b.WriteString(yamlQuote(pluginRef))
	b.WriteString("\n")
	b.WriteString("      config:\n")
	b.WriteString("        cliPath: ")
	b.WriteString(yamlQuote(cliRef))
	b.WriteString("\n")
	if toolPrefix != "" {
		b.WriteString("        toolPrefix: ")
		b.WriteString(yamlQuote(toolPrefix))
		b.WriteString("\n")
	}
	if debug {
		b.WriteString("        debug: true\n")
	}
	b.WriteString(blockEnd)
	b.WriteString("\n")
	return b.String()
}

func yamlQuote(s string) string {
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

func hasUnmanagedEntry(content string) bool {
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "- id: "+PluginID || trimmed == `id: `+PluginID ||
			trimmed == `- id: "`+PluginID+`"` || trimmed == `- id: '`+PluginID+`'` {
			return true
		}
	}
	return false
}

func stripEmptyFlowSequence(content string) string {
	lines := strings.Split(content, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		comment, matched := emptyFlowSequenceComment(trimmed)
		if !matched {
			kept = append(kept, line)
			continue
		}
		if comment != "" {
			if idx := strings.Index(line, "["); idx >= 0 {
				kept = append(kept, strings.TrimRight(line[:idx], " \t")+comment)
			}
		}
	}
	return strings.Join(kept, "\n")
}

// emptyFlowSequenceComment matches a standalone empty flow-style YAML list
// (for example the default "[]" line) and returns any trailing comment.
func emptyFlowSequenceComment(trimmed string) (string, bool) {
	if !strings.HasPrefix(trimmed, "[") {
		return "", false
	}
	end := strings.Index(trimmed, "]")
	if end < 0 || strings.TrimSpace(trimmed[1:end]) != "" {
		return "", false
	}
	tail := strings.TrimSpace(trimmed[end+1:])
	if tail == "" {
		return "", true
	}
	if strings.HasPrefix(tail, "#") {
		return tail, true
	}
	return "", false
}

func patchYAMLWithoutComments(content string) string {
	var parts []string
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		parts = append(parts, trimmed)
	}
	return strings.Join(parts, "\n")
}

func hasMixedFlowList(content string) bool {
	body := patchYAMLWithoutComments(content)
	for _, line := range strings.Split(body, "\n") {
		if _, ok := emptyFlowSequenceComment(line); ok && strings.Contains(body, "\n") {
			return true
		}
	}
	return false
}

func hasOnlyCommentsOrBlank(content string) bool {
	return patchYAMLWithoutComments(content) == ""
}

func upsertManagedBlock(patchPath, block string) error {
	if err := os.MkdirAll(filepath.Dir(patchPath), 0o755); err != nil {
		return err
	}
	existingBytes, err := os.ReadFile(patchPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	existing := strings.ReplaceAll(string(existingBytes), "\r\n", "\n")
	existing = stripEmptyFlowSequence(existing)

	if updated, replaced := replaceManagedBlock(existing, block); replaced {
		return os.WriteFile(patchPath, []byte(updated), 0o644)
	}
	if hasUnmanagedEntry(existing) {
		return fmt.Errorf("found an existing unmanaged %q entry; remove it or manage it manually", PluginID)
	}
	if body := patchYAMLWithoutComments(existing); strings.HasPrefix(body, "[") {
		return fmt.Errorf("%s uses a flow-style YAML list; convert it to block-style before installing", patchPath)
	}

	var out strings.Builder
	trimmed := strings.TrimRight(existing, "\n")
	if trimmed != "" {
		out.WriteString(trimmed)
		out.WriteString("\n\n")
	}
	out.WriteString(block)
	return os.WriteFile(patchPath, []byte(out.String()), 0o644)
}

func removeManagedBlock(patchPath string) (bool, error) {
	b, err := os.ReadFile(patchPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	existing := strings.ReplaceAll(string(b), "\r\n", "\n")
	updated, replaced := replaceManagedBlock(existing, "")
	if !replaced {
		return false, nil
	}
	cleaned := strings.TrimRight(updated, "\n")
	if hasOnlyCommentsOrBlank(cleaned) {
		if cleaned == "" {
			cleaned = "[]"
		} else {
			cleaned = strings.TrimRight(cleaned, "\n") + "\n[]\n"
		}
	}
	if cleaned != "" && !strings.HasSuffix(cleaned, "\n") {
		cleaned += "\n"
	}
	return true, os.WriteFile(patchPath, []byte(cleaned), 0o644)
}

func replaceManagedBlock(content, replacement string) (string, bool) {
	startIdx := strings.Index(content, blockBegin)
	if startIdx < 0 {
		return content, false
	}
	endMarkerIdx := strings.Index(content[startIdx:], blockEnd)
	if endMarkerIdx < 0 {
		return content, false
	}
	endIdx := startIdx + endMarkerIdx + len(blockEnd)
	if endIdx < len(content) && content[endIdx] == '\n' {
		endIdx++
	}
	prefix := content[:startIdx]
	suffix := content[endIdx:]
	if replacement == "" {
		// Avoid leaving triple blank lines where the block was removed.
		prefix = strings.TrimRight(prefix, "\n")
		suffix = strings.TrimLeft(suffix, "\n")
		if prefix != "" && suffix != "" {
			return prefix + "\n\n" + suffix, true
		}
		return prefix + suffix, true
	}
	return prefix + replacement + suffix, true
}

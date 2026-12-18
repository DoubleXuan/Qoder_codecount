package hook

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"qoder-codecount/internal/client/config"
	"qoder-codecount/internal/client/gitutil"
	"qoder-codecount/internal/client/store"
	"qoder-codecount/pkg/attribution"
	"qoder-codecount/pkg/model"
)

// ParsedHookInput normalizes heterogeneous hook JSON payloads across Qoder CN IDE and Qoder CN CLI versions.
type ParsedHookInput struct {
	Failed       bool
	Edits        []replacement
	CallID       string
	WrittenPaths []string
	ToolName     string
	Command      string
	FilePaths    []string
	CWD          string
	SessionID    string
	ModelName    string
}

// ParseQoderHookJSON tolerantly extracts tool name, target file paths, command, cwd, session_id, and model from stdin JSON.
func ParseQoderHookJSON(raw []byte) ParsedHookInput {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ParsedHookInput{}
	}
	out := ParsedHookInput{
		CallID:    firstString(m, "tool_use_id", "tool_call_id", "toolCallId", "toolUseId"),
		ToolName:  firstString(m, "tool_name", "toolName", "tool", "name"),
		Command:   firstString(m, "command", "cmd", "command_line", "CommandLine"),
		CWD:       firstString(m, "cwd", "workspace", "workspace_dir", "working_directory", "project_dir"),
		SessionID: firstString(m, "session_id", "sessionId", "conversation_id", "conversationId"),
		ModelName: firstString(m, "model", "model_name", "modelName"),
	}

	// Collect candidate file paths from top-level or nested tool_input / input / arguments
	seen := make(map[string]struct{})
	addPath := func(p string) {
		p = strings.TrimSpace(p)
		if strings.HasPrefix(p, "file://") {
			p = strings.TrimPrefix(p, "file://")
		}
		if p == "" {
			return
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out.FilePaths = append(out.FilePaths, p)
		}
	}

	extractPathsFromMap := func(obj map[string]any) {
		if e, ok := parseReplacement(obj); ok {
			out.Edits = append(out.Edits, e)
		}
		for _, k := range []string{
			"file_path", "filePath", "filepath", "path", "target_file", "targetFile", "TargetFile",
			"absolute_path", "absolutePath", "AbsolutePath", "filename", "file", "notebook_path", "uri", "file_uri",
		} {
			if s, ok := obj[k].(string); ok {
				addPath(s)
			}
		}
		// Handle multi-file / MultiEdit arrays
		for _, k := range []string{"files", "paths", "edits"} {
			if arr, ok := obj[k].([]any); ok {
				for _, item := range arr {
					if s, ok := item.(string); ok {
						addPath(s)
					} else if sub, ok := item.(map[string]any); ok {
						if e, ok := parseReplacement(sub); ok {
							out.Edits = append(out.Edits, e)
						}
						for _, sk := range []string{"file_path", "filePath", "path", "target_file"} {
							if s, ok := sub[sk].(string); ok {
								addPath(s)
							}
						}
					}
				}
			}
		}
	}

	// Treat output metadata separately from the requested tool input paths.
	for _, obj := range []any{m, m["tool_response"], m["tool_result"]} {
		fields, _ := obj.(map[string]any)
		success, hasSuccess := fields["success"].(bool)
		if (hasSuccess && !success) || fields["is_error"] == true || fields["status"] == "failed" {
			out.Failed = true
		}
		for _, key := range []string{"edited_files", "modified_files", "changed_files", "written_files"} {
			files, present := fields[key].([]any)
			if present && out.WrittenPaths == nil {
				out.WrittenPaths = []string{}
			}
			for _, v := range files {
				name, _ := v.(string)
				if entry, ok := v.(map[string]any); ok {
					name = firstString(entry, "file_path", "filePath", "path")
				}
				if name != "" {
					out.WrittenPaths = append(out.WrittenPaths, strings.TrimPrefix(name, "file://"))
				}
			}
		}
	}
	extractPathsFromMap(m)
	for _, k := range []string{"tool_input", "toolInput", "input", "arguments", "params"} {
		if sub, ok := m[k].(map[string]any); ok {
			extractPathsFromMap(sub)
			if out.CWD == "" {
				out.CWD = firstString(sub, "cwd", "workspace")
			}
			if out.Command == "" {
				out.Command = firstString(sub, "command", "cmd", "command_line", "CommandLine")
			}
		} else if s, ok := m[k].(string); ok {
			// Sometimes tool_input is a JSON-encoded string
			var sub map[string]any
			if json.Unmarshal([]byte(s), &sub) == nil {
				extractPathsFromMap(sub)
				if out.Command == "" {
					out.Command = firstString(sub, "command", "cmd", "command_line", "CommandLine")
				}
			}
		}
	}

	return out
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func appendDebugLog(event string, raw []byte) {
	dir, err := config.DataDir()
	if err != nil {
		return
	}
	_ = os.MkdirAll(dir, 0o755)
	f, err := os.OpenFile(filepath.Join(dir, "hook-debug.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	entry := map[string]any{
		"ts":    time.Now().Format(time.RFC3339),
		"event": event,
		"raw":   string(raw),
	}
	if b, err := json.Marshal(entry); err == nil {
		_, _ = f.Write(append(b, '\n'))
	}
}

// ReadToolEvent lets the CLI discard read-only tools before opening SQLite.
func ReadToolEvent(cfg config.Config, event string, r io.Reader) (ParsedHookInput, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return ParsedHookInput{}, err
	}
	if cfg.DebugHookLog {
		appendDebugLog(event, raw)
	}
	return ParseQoderHookJSON(raw), nil
}

func HandlePreTool(st *store.Store, cfg config.Config, r io.Reader) error {
	parsed, err := ReadToolEvent(cfg, "pre-tool", r)
	if err != nil || parsed.ReadOnly() {
		return err
	}
	return parsed.PreTool(st, cfg)
}

func (parsed ParsedHookInput) PreTool(st *store.Store, cfg config.Config) error {
	cwd := parsed.CWD
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	// Explicit file editing uses a per-path pre-image, even for new files.
	if len(parsed.FilePaths) > 0 && parsed.Command == "" {
		staged := map[string]map[string]string{}
		contexts := editContexts{}
		for _, fp := range parsed.FilePaths {
			ctx, path, abs, ok := contexts.toolFile(cwd, fp)
			root := ctx.RepoRoot
			if !ok {
				continue
			}
			content, err := readToolFile(abs)
			if err != nil && !os.IsNotExist(err) {
				// Discard any older snapshot for a reused call key.
				if _, _, err := st.PopPreToolSnapshot(root, parsed.callKey(), path); err != nil {
					return err
				}
				continue
			}
			if _, ok := staged[root]; !ok {
				staged[root], _ = gitutil.StagedBlobs(root)
			}
			encoded, err := captureEdit(editBase{Before: content, Head: ctx.Head, Branch: ctx.Branch, Staged: staged[root][path], Edits: parsed.fileEdits(cwd, abs)})
			if err != nil {
				return err
			}
			if err := st.SavePreToolSnapshot(root, parsed.callKey(), path, encoded); err != nil {
				return err
			}
		}
		return nil
	}

	ctx, err := gitutil.ResolveRepoContext(cwd)
	repoRoot := ctx.RepoRoot
	if err != nil {
		return nil
	}
	key := parsed.callKey()
	if err := st.ClearShell(repoRoot, key); err != nil {
		return err
	}
	base, err := captureWorktree(ctx, func(path, content string) error {
		return st.SavePreToolSnapshot(repoRoot, key, path, content)
	})
	if err != nil {
		return err
	}
	commitAt := gitCommitCommand.FindStringIndex(parsed.Command)
	if cfg.StrictShellOutputs || commitAt == nil || commitAt[0] == 0 || base.Staged == nil {
		return nil
	}
	return st.BeginShellCommit(store.ShellCommit{Root: repoRoot, Key: key, Session: parsed.SessionID, Base: base.Head, Tool: formatShellToolName(parsed.ToolName, parsed.Command), Model: parsed.ModelName})
}

// HandlePostTool processes a Qoder CN / Qoder CN CLI PostToolUse hook event.
func HandlePostTool(st *store.Store, cfg config.Config, r io.Reader) error {
	parsed, err := ReadToolEvent(cfg, "post-tool", r)
	if err != nil || parsed.ReadOnly() {
		return err
	}
	return parsed.PostTool(st, cfg)
}

func (parsed ParsedHookInput) PostTool(st *store.Store, cfg config.Config) error {
	cwd := parsed.CWD
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	if len(parsed.FilePaths) > 0 && parsed.Command == "" {
		toolLabel := parsed.ToolName
		if toolLabel == "" {
			toolLabel = "Agent"
		}
		contexts := editContexts{}
		for _, fp := range parsed.FilePaths {
			ctx, path, abs, ok := contexts.toolFile(cwd, fp)
			root := ctx.RepoRoot
			if !ok {
				continue
			}

			matched, before, err := parsed.takeBaseline(st, root, path)
			usable := matched != ""
			if err != nil {
				return err
			}
			outputs := parsed.outputs(root, cwd)
			if outputs != nil && !outputs[path] {
				st.TouchTurnFile(root, parsed.SessionID, path)
				continue
			}
			var base editBase
			if usable && strings.HasPrefix(before, editPrefix) {
				if err := json.Unmarshal([]byte(strings.TrimPrefix(before, editPrefix)), &base); err != nil {
					return err
				}
				before = base.Before
				if base.Branch != ctx.Branch || (base.Head != ctx.Head && gitutil.BlobID(root, base.Head, path) != gitutil.BlobID(root, ctx.Head, path)) {
					st.TouchTurnFile(root, parsed.SessionID, path)
					continue
				}
			}
			if len(base.Edits) == 0 {
				base.Edits = parsed.fileEdits(cwd, abs)
			}

			if !usable {
				before, usable, err = turnFileBaseline(st, ctx, parsed.SessionID, path, &base)
				if err != nil {
					return err
				}
			}
			if !usable {
				continue
			}
			after, err := readToolFile(abs)
			if os.IsNotExist(err) {
				if err := st.ConsumeAllUnconsumedForFiles(root, []string{path}); err != nil {
					return err
				}
				st.TouchTurnFile(root, parsed.SessionID, path)
				continue
			}
			if err != nil {
				continue
			}
			n, err := recordAddedSnapshots(st, cfg, root, path, before, after, toolLabel, parsed.ModelName, parsed.SessionID, base)
			if err != nil {
				return err
			}
			st.RecordHookEvent("post-tool", toolLabel, root, n, path)
		}
		return nil
	}

	return postShellTool(st, cfg, parsed, cwd)
}

// HandlePromptSubmit runs on Qoder's UserPromptSubmit event right before an Agent turn begins,
// capturing a session-isolated baseline of any already-dirty working tree files.
func HandlePromptSubmit(st *store.Store, cfg config.Config, r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if cfg.DebugHookLog {
		appendDebugLog("prompt-submit", raw)
	}
	parsed := ParseQoderHookJSON(raw)
	cwd := parsed.CWD
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	ctx, err := gitutil.ResolveRepoContext(cwd)
	repoRoot := ctx.RepoRoot
	if err != nil {
		st.RecordHookEvent("prompt-submit", "", cwd, 0, "not_git_repo")
		return nil
	}
	if err := st.StartTurn(repoRoot, parsed.SessionID); err != nil {
		return err
	}
	if _, err := captureWorktree(ctx, func(path, content string) error {
		return st.SaveTurnSnapshot(repoRoot, parsed.SessionID, path, content)
	}); err != nil {
		_ = st.ClearTurnSnapshots(repoRoot, parsed.SessionID)
		return err
	}
	st.RecordHookEvent("prompt-submit", "", repoRoot, 0, "")
	return nil
}

// HandleStop runs on Qoder's Stop event when the Agent completes its response.
// Only use explicit output paths. A prompt and a dirty worktree alone do not prove who wrote a file.
func HandleStop(st *store.Store, cfg config.Config, r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if cfg.DebugHookLog {
		appendDebugLog("stop", raw)
	}
	parsed := ParseQoderHookJSON(raw)
	cwd := parsed.CWD
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	ctx, err := gitutil.ResolveRepoContext(cwd)
	repoRoot := ctx.RepoRoot
	if err != nil {
		return nil
	}
	defer func() { _ = st.ClearTurnSnapshots(repoRoot, parsed.SessionID) }()

	outputs := parsed.outputs(repoRoot, cwd)
	if len(outputs) == 0 {
		st.RecordHookEvent("stop", "Agent", repoRoot, 0, "no_explicit_outputs")
		return nil
	}
	dirty, err := gitutil.DirtyPaths(repoRoot)
	if err != nil {
		return err
	}
	totalFallback := 0
	for relPath := range outputs {
		if !dirty[relPath] {
			continue
		}
		var base editBase
		before, usable, err := turnFileBaseline(st, ctx, parsed.SessionID, relPath, &base)
		if err != nil {
			return err
		}
		if !usable {
			continue
		}
		after, err := readToolFile(filepath.Join(repoRoot, filepath.FromSlash(relPath)))
		if err != nil {
			continue
		}
		n, err := recordAddedSnapshots(st, cfg, repoRoot, relPath, before, after, "Agent", parsed.ModelName, parsed.SessionID, base)
		if err != nil {
			return err
		}
		totalFallback += n
	}
	st.RecordHookEvent("stop", "Agent", repoRoot, totalFallback, "")
	return nil
}

const maxBashFileSize = 5 * 1024 * 1024 // 5MB safety guard; binary files are skipped via NUL-byte check

func isBinaryContent(b []byte) bool {
	n := len(b)
	if n > 8192 {
		n = 8192
	}
	for i := 0; i < n; i++ {
		if b[i] == 0 {
			return true
		}
	}
	return false
}

func isReadOnlyTool(toolName string) bool {
	t := strings.ToLower(strings.TrimSpace(toolName))
	t = strings.TrimPrefix(t, "dsh:")
	switch t {
	case "read", "read_file", "readfile", "view_file", "view_file_outline", "view_code_item",
		"grep", "grep_search", "ripgrep", "glob", "find", "find_by_name", "find_files",
		"ls", "list_dir", "list_files", "listdir", "search", "codebase_search", "semantic_search",
		"web_search", "websearch", "web_fetch", "webfetch", "fetch", "read_url_content",
		"todowrite", "todoread", "task", "ask_user_question", "askuserquestion", "think", "plan":
		return true
	}
	return false
}

func formatShellToolName(toolName, command string) string {
	base := strings.TrimSpace(toolName)
	if base == "" {
		base = "Bash"
	}
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return base
	}
	// Strip leading `cd <dir> &&` or `cd <dir>;` segments to show the real command
	for {
		lower := strings.ToLower(cmd)
		if !strings.HasPrefix(lower, "cd ") {
			break
		}
		if idx := strings.Index(cmd, "&&"); idx >= 0 {
			cmd = strings.TrimSpace(cmd[idx+2:])
			continue
		}
		if idx := strings.Index(cmd, ";"); idx >= 0 {
			cmd = strings.TrimSpace(cmd[idx+1:])
			continue
		}
		break
	}
	fields := strings.Fields(cmd)
	for i, f := range fields {
		if strings.Contains(f, "=") && !strings.HasPrefix(f, "-") {
			continue
		}
		if f == "sudo" || f == "env" || f == "nohup" {
			continue
		}
		prog := filepath.Base(strings.Trim(f, `"'`))
		if prog != "" && len(prog) <= 24 {
			if prog == "git" && i+1 < len(fields) && !strings.HasPrefix(fields[i+1], "-") {
				sub := strings.Trim(fields[i+1], `"'`)
				if len(sub) <= 16 {
					return base + ":git " + sub
				}
			}
			return base + ":" + prog
		}
		break
	}
	return base
}

// HandleRecordCompletion records inline completion events sent by the Qoder CN IDE extension.
func HandleRecordCompletion(st *store.Store, cfg config.Config, r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	raw = []byte(strings.TrimSpace(string(raw)))
	if len(raw) == 0 {
		return nil
	}

	var events []model.CompletionEvent
	if raw[0] == '[' {
		if err := json.Unmarshal(raw, &events); err != nil {
			return err
		}
	} else {
		var single model.CompletionEvent
		if err := json.Unmarshal(raw, &single); err != nil {
			return err
		}
		events = []model.CompletionEvent{single}
	}

	type resolvedCompletion struct {
		ev       model.CompletionEvent
		absPath  string
		repoRoot string
		relPath  string
	}
	resolved := make([]resolvedCompletion, 0, len(events))
	// Do not share roots across batches or assume sibling directories
	// belong to one repo (nested worktrees and submodules).
	roots := make(map[string]string)
	for _, ev := range events {
		if strings.TrimSpace(ev.FilePath) == "" || (ev.Text == "" && ev.Source != "undo" && ev.Source != "redo") {
			continue
		}
		absPath := ev.FilePath
		if !filepath.IsAbs(absPath) {
			if wd, err := os.Getwd(); err == nil {
				absPath = filepath.Join(wd, absPath)
			}
		}
		dir := filepath.Dir(absPath)
		repoRoot, ok := roots[dir]
		if !ok {
			repoRoot, err = gitutil.RepoRoot(dir)
			if err != nil {
				continue
			}
			roots[dir] = repoRoot
		}
		relPath, err := gitutil.RelPath(repoRoot, absPath)
		if err != nil || strings.HasPrefix(relPath, "../") {
			continue
		}
		resolved = append(resolved, resolvedCompletion{ev: ev, absPath: absPath, repoRoot: repoRoot, relPath: relPath})
	}

	// Reorder multi-hunk Undo operations from the same editor event to run bottom-to-top
	// (descending StartLine) so shifting upper hunks never corrupts the pre-undo coordinates of lower hunks (#9).
	for i := 0; i < len(resolved); {
		if resolved[i].ev.Source != "undo" {
			i++
			continue
		}
		j := i + 1
		for j < len(resolved) &&
			resolved[j].ev.Source == "undo" &&
			resolved[j].repoRoot == resolved[i].repoRoot &&
			resolved[j].relPath == resolved[i].relPath &&
			((resolved[i].ev.RevisionGroup > 0 && resolved[j].ev.RevisionGroup == resolved[i].ev.RevisionGroup) ||
				(resolved[i].ev.RevisionGroup == 0 && resolved[j].ev.RevisionGroup == 0 && resolved[j].ev.StartLine > resolved[j-1].ev.StartLine)) {
			j++
		}
		if j-i > 1 {
			sort.SliceStable(resolved[i:j], func(a, b int) bool {
				return resolved[i+a].ev.StartLine > resolved[i+b].ev.StartLine
			})
		}
		i = j
	}

	var disk completionDisk
	for _, item := range resolved {
		ev, absPath, repoRoot, relPath := item.ev, item.absPath, item.repoRoot, item.relPath

		if ev.Source == "undo" || ev.Source == "redo" {
			if err := st.ReviseCompletion(repoRoot, relPath, ev); err != nil {
				return err
			}
			continue
		}
		// If an explicit Agent file-edit tool is actively modifying this exact file right now
		// (between PreToolUse and PostToolUse), skip the .vsix editor echo so it cannot overwrite
		// prior snapshots before PostToolUse rebases them.
		if st.HasActivePreToolForFile(repoRoot, relPath) {
			continue
		}
		ts := ev.Timestamp
		if ts.IsZero() {
			ts = time.Now()
		}
		startLine := ev.StartLine
		if startLine <= 0 {
			startLine = 1
		}

		lines := strings.Split(strings.ReplaceAll(ev.Text, "\r\n", "\n"), "\n")
		toolName := "inline_completion"
		if ev.Inferred {
			toolName = "inferred_completion"
		}
		var snaps []model.AISnapshotLine
		for i, line := range lines {
			norm := attribution.NormalizeLine(line)
			if cfg.IgnoreBlankLines && norm == "" {
				continue
			}
			ln := startLine + i
			fp := attribution.Fingerprint(norm)

			snaps = append(snaps, model.AISnapshotLine{
				RepoRoot:    repoRoot,
				FilePath:    relPath,
				LineNumber:  ln,
				Content:     line,
				Normalized:  norm,
				Fingerprint: fp,
				Source:      model.SourceCompletion,
				ToolName:    toolName,
				ModelName:   ev.ModelName,
				CreatedAt:   ts,
			})
		}
		diskFPs := disk.fingerprints(absPath)
		inserted, err := st.RecordCompletionSnapshots(repoRoot, relPath, startLine, ev.ShiftFromLine, ev.LineDelta, diskFPs, snaps)
		if err != nil {
			return err
		}
		if inserted > 0 {
			st.RecordHookEvent("completion", toolName, repoRoot, inserted, relPath)
		}
	}
	return nil
}

// Keep one file per batch. Re-check identity, size and mtime for editor
// saves, including atomic replacements. Never read an unbounded file.
type completionDisk struct {
	path  string
	info  os.FileInfo
	lines []string
}

func (d *completionDisk) fingerprints(absPath string) []string {
	info, err := os.Stat(absPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxBashFileSize {
		return nil
	}
	if d.path == absPath && d.info != nil && os.SameFile(d.info, info) && d.info.Size() == info.Size() && d.info.ModTime().Equal(info.ModTime()) {
		return d.lines
	}
	f, err := os.Open(absPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	// On Windows os.Stat can defer file ID lookup until SameFile.
	// Capture the original handle's ID before an editor can replace it.
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBashFileSize {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBashFileSize+1))
	if err != nil || len(b) == 0 || len(b) > maxBashFileSize {
		return nil
	}
	diskLines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	out := make([]string, len(diskLines))
	for i, line := range diskLines {
		norm := attribution.NormalizeLine(line)
		if norm != "" {
			out[i] = attribution.Fingerprint(norm)
		}
	}
	*d = completionDisk{path: absPath, info: info, lines: out}
	return out
}

func resolveAbsPath(cwd, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(cwd, p))
}

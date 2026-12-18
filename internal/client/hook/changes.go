package hook

import (
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"qoder-codecount/internal/client/config"
	"qoder-codecount/internal/client/gitutil"
	"qoder-codecount/internal/client/store"
	"qoder-codecount/pkg/attribution"
	"qoder-codecount/pkg/model"
)

// Shell captures contain per-file rows too. Keep them separate from editor
// tools so an asymmetric PostToolUse cannot consume a shell's dirty baseline.
func (p ParsedHookInput) sessionKey() string {
	session := p.SessionID
	if session == "" {
		session = "default"
	}
	if len(p.FilePaths) == 0 || p.Command != "" {
		return "\x1eshell:" + session
	}
	return session
}

// Tool IDs isolate overlapping calls inside a session when supplied by the client.
func (p ParsedHookInput) callKey() string {
	session := p.sessionKey()
	if p.CallID != "" {
		return session + "\x1f" + p.CallID
	}
	return session
}

func (p ParsedHookInput) takeBaseline(st *store.Store, root, path string) (string, string, error) {
	session := ""
	if p.SessionID != "" {
		session = p.sessionKey()
	}
	return st.TakeToolBaseline(root, session, p.callKey(), path)
}

var gitCommitCommand = regexp.MustCompile(`(?i)(^|[;&|\n])\s*(?:[\w./:\\-]+[/\\])?git(?:\.exe)?\s+commit(?:\s|$)`)
var readOnlyCommand = regexp.MustCompile(`(?i)^\s*(?:(?:git\s+(?:status|log|diff|show|rev-parse|branch --show-current))|ls|pwd|cat|rg|grep|head|tail|wc|sleep|echo|printf)(?:\s|$)`)
var simpleRedirect = regexp.MustCompile(`^\s*(?:echo|printf|cat)\s+[^;&|<>\n]*>>?\s*([^\s<>;&|]+)\s*$`)

func (p ParsedHookInput) ReadOnly() bool {
	if isReadOnlyTool(p.ToolName) {
		return true
	}
	if p.ToolName == "" && p.Command == "" && len(p.FilePaths) == 0 && p.WrittenPaths == nil {
		return true
	}
	return !strings.ContainsAny(p.Command, ";&|>\n`$") && readOnlyCommand.MatchString(p.Command) && !strings.Contains(p.Command, "--output")
}

// Prefer the tool's reported output list. A literal redirect from a simple
// command also has a known target. Never execute command text to infer paths.
func (p ParsedHookInput) outputs(root, cwd string) map[string]bool {
	paths := p.WrittenPaths
	if p.Failed && paths == nil {
		return map[string]bool{}
	}
	if paths == nil {
		if m := simpleRedirect.FindStringSubmatch(p.Command); m != nil && !strings.ContainsAny(m[1], "$`~*") {
			paths = []string{strings.Trim(m[1], `"'`)}
		}
	}
	if paths == nil {
		return nil
	}
	out := map[string]bool{}
	for _, path := range paths {
		if rel, err := gitutil.RelPath(root, resolveAbsPath(cwd, path)); err == nil && !strings.HasPrefix(rel, "../") {
			out[rel] = true
		}
	}
	return out
}

func snapshotsForLines(root, path, tool, modelName, session string, added []attribution.AddedLine) []model.AISnapshotLine {
	now := time.Now()
	var lines []model.AISnapshotLine
	for _, al := range added {
		norm := attribution.NormalizeLine(al.Content)
		if norm == "" {
			continue
		}
		lines = append(lines, model.AISnapshotLine{RepoRoot: root, FilePath: path, LineNumber: al.LineNumber, Content: al.Content, Normalized: norm, Fingerprint: attribution.Fingerprint(norm), Source: model.SourceAgent, ToolName: tool, ModelName: modelName, SessionID: session, CreatedAt: now})
	}
	return lines
}

// Align snapshots to the PRE-tool text first. A human may already have changed
// their content; keep the original fingerprint when the tool left that line alone.
func recordAddedSnapshots(st *store.Store, cfg config.Config, root, path, before, after, tool, modelName, session string, base editBase) (int, error) {
	if before == after {
		return 0, nil
	}
	prior, err := st.GetAISnapshots(root, path)
	if err != nil {
		return 0, err
	}
	var added []attribution.AddedLine
	var moves map[int64]int
	var reformatted []model.AISnapshotLine
	if len(prior) == 0 {
		added = attribution.ComputeAddedLines(before, after)
	} else {
		var kept map[int]int
		added, kept = attribution.LineChanges(before, after)
		opts := attribution.DefaultOptions()
		opts.SimilarityThreshold = cfg.SimilarityThreshold
		opts.IgnoreBlankLines = cfg.IgnoreBlankLines
		moves, reformatted = attribution.RebaseSnapshots(prior, before, kept, opts)
	}
	added = constrainAdded(before, added, base.Edits)
	lines := snapshotsForLines(root, path, tool, modelName, session, added)
	identity := fileIdentity(filepath.Join(root, path))
	for i := range lines {
		lines[i].BaseHead, lines[i].BaseBranch, lines[i].StagedBlob, lines[i].FileIdentity = base.Head, base.Branch, base.Staged, identity
	}
	batch := generationBatch(cfg, root, base.Branch, lines)
	if err := st.RecordAgentEdit(moves, append(reformatted, lines...), batch); err != nil {
		return 0, err
	}
	st.TouchTurnFile(root, session, path)
	return len(lines), nil
}

// Compare the committed blob with both pre-command images, not just the
// working tree. A shell may commit an older, already-staged human edit.
func shellCommitSnapshots(st *store.Store, c store.ShellCommit, b worktreeBaseline, sha string, fd attribution.FileDiff) []model.AISnapshotLine {
	if fd.IsBinary || len(fd.AddedLines) == 0 {
		return nil
	}
	paths := []string{fd.FilePath}
	if fd.OldFilePath != "" && fd.OldFilePath != fd.FilePath {
		paths = append(paths, fd.OldFilePath)
	}
	var preimages []string
	for _, path := range paths {
		if b.Unreadable[path] {
			return nil
		}
		before, dirty, err := st.PreToolContent(c.Root, c.Key, path)
		if err != nil {
			return nil
		}
		if dirty {
			preimages = append(preimages, before)
		}
		if oid := b.Staged[path]; oid != "" {
			content, err := gitutil.BaselineBlob(c.Root, oid, maxBashFileSize)
			if err != nil || isBinaryContent([]byte(content)) {
				return nil
			}
			preimages = append(preimages, content)
		}
	}
	lines := fd.AddedLines
	if len(preimages) != 0 {
		after, err := gitutil.BaselineFile(c.Root, sha, filepath.ToSlash(fd.FilePath), maxBashFileSize)
		if err != nil || isBinaryContent([]byte(after)) {
			return nil
		}
		for _, before := range preimages {
			changed := map[int]bool{}
			for _, l := range attribution.ComputeAddedLines(before, after) {
				changed[l.LineNumber] = true
			}
			var filtered []attribution.AddedLine
			for _, l := range lines {
				if changed[l.LineNumber] {
					filtered = append(filtered, l)
				}
			}
			lines = filtered
			if len(lines) == 0 {
				break
			}
		}
	}
	return snapshotsForLines(c.Root, fd.FilePath, c.Tool, c.Model, c.Session, lines)
}

package hook

import (
	"os"
	"path/filepath"

	"qoder-codecount/internal/client/config"
	"qoder-codecount/internal/client/gitutil"
	"qoder-codecount/internal/client/store"
	"qoder-codecount/pkg/attribution"
)

func postShellTool(st *store.Store, cfg config.Config, parsed ParsedHookInput, cwd string) error {
	ctx, err := gitutil.ResolveRepoContext(cwd)
	root := ctx.RepoRoot
	if err != nil {
		st.RecordHookEvent("post-tool-skip", parsed.ToolName, cwd, 0, "not_git_repo")
		return nil
	}

	outputs := parsed.outputs(root, cwd)
	key, marker, err := parsed.takeBaseline(st, root, "")
	if err != nil {
		return err
	}
	if key != "" {
		defer st.ClearShell(root, key)
	}
	base, valid := decodeBaseline(marker)
	paired := key != "" && valid
	if paired && !base.current(ctx) {
		// A commit inside the command is handled by the Git hook. Comparing
		// unrelated trees after a checkout would attribute pre-existing code.
		st.RecordHookEvent("post-tool-skip", parsed.ToolName, root, 0, "changed_head_or_branch")
		return nil
	}
	if !paired && outputs == nil {
		st.RecordHookEvent("post-tool-skip", parsed.ToolName, root, 0, "missing_pre_tool")
		return nil
	}
	dirty, err := gitutil.DirtyPaths(root)
	if err != nil {
		return err
	}
	// Examine the pre-command paths too: restoring a tracked file to HEAD or
	// deleting an untracked file removes it from the post-command git status.
	paths := make(map[string]bool, len(outputs))
	for path := range outputs {
		paths[path] = true
	}
	if paired {
		prePaths, err := st.PreToolPaths(root, key)
		if err != nil {
			return err
		}
		for _, path := range prePaths {
			paths[path] = true
		}
		for path := range base.Unreadable {
			paths[path] = true
		}
		if outputs == nil && !cfg.StrictShellOutputs {
			for path := range dirty {
				paths[path] = true
			}
		}
	}

	tool := formatShellToolName(parsed.ToolName, parsed.Command)
	var cleared []string
	total := 0
	for path := range paths {
		evidence := base.edit(path)
		var before string
		var usable bool
		if !paired {
			before, usable, err = turnFileBaseline(st, ctx, parsed.SessionID, path, &evidence)
			if err != nil {
				return err
			}
			if !usable {
				continue
			}
		}
		if !dirty[path] {
			cleared = append(cleared, path)
			continue
		}
		after, err := readToolFile(filepath.Join(root, filepath.FromSlash(path)))
		if os.IsNotExist(err) {
			cleared = append(cleared, path)
			continue
		}
		if err != nil {
			continue
		}
		if paired {
			before, usable, err = st.PreToolContent(root, key, path)
			if err != nil {
				return err
			}
			if !usable {
				before, usable = base.cleanFile(root, path)
			}
			if !usable {
				continue
			}
		}
		if before == after {
			continue
		}
		if oid := base.Staged[path]; paired && oid != "" {
			staged, err := gitutil.BaselineBlob(root, oid, maxBashFileSize)
			if err == nil && staged == after {
				// git restore defaults to the index, so Git status may still
				// be dirty. Keep exact evidence for lines that remain staged,
				// but do not count the restored contents as a new AI edit.
				if err := retireRestoredEvidence(st, root, path, after); err != nil {
					return err
				}
				st.TouchTurnFile(root, parsed.SessionID, path)
				continue
			}
		}
		if (outputs != nil && !outputs[path]) || (cfg.StrictShellOutputs && outputs == nil) {
			continue
		}
		n, err := recordAddedSnapshots(st, cfg, root, path, before, after, tool, parsed.ModelName, parsed.SessionID, evidence)
		if err != nil {
			return err
		}
		total += n
	}
	if err := st.ConsumeAllUnconsumedForFiles(root, cleared); err != nil {
		return err
	}
	for _, path := range cleared {
		st.TouchTurnFile(root, parsed.SessionID, path)
	}
	if cfg.StrictShellOutputs && outputs == nil {
		st.RecordHookEvent("post-tool-skip", parsed.ToolName, root, 0, "no_explicit_outputs")
	} else {
		st.RecordHookEvent("post-tool", tool, root, total, "")
	}
	return nil
}

func retireRestoredEvidence(st *store.Store, root, path, restored string) error {
	snaps, err := st.GetAISnapshots(root, path)
	if err != nil {
		return err
	}
	lines := attribution.ComputeAddedLines("", restored)
	var retire []int64
	for _, snap := range snaps {
		n := snap.LineNumber
		if n < 1 || n > len(lines) || attribution.NormalizeLine(lines[n-1].Content) != snap.Normalized {
			retire = append(retire, snap.ID)
		}
	}
	return st.RetireRestoredSnapshots(root, path, retire)
}

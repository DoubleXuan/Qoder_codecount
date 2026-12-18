package hook

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qoder-codecount/internal/client/config"
	"qoder-codecount/internal/client/gitutil"
	"qoder-codecount/internal/client/store"
	"qoder-codecount/pkg/attribution"
	"qoder-codecount/pkg/model"
)

type replacement struct {
	Old, New, Path string
	All            bool
}
type editBase struct {
	Before, Head, Branch, Staged string
	Edits                        []replacement
}

const editPrefix = "\x00edit-v1:"

func captureEdit(b editBase) (string, error) {
	data, err := json.Marshal(b)
	return editPrefix + string(data), err
}

func parseReplacement(obj map[string]any) (replacement, bool) {
	read := func(keys ...string) (string, bool) {
		for _, k := range keys {
			if s, ok := obj[k].(string); ok {
				return s, true
			}
		}
		return "", false
	}
	old, ok := read("old_string", "oldString", "old_str")
	next, found := read("new_string", "newString", "new_str")
	all, _ := obj["replace_all"].(bool)
	path := firstString(obj, "file_path", "filePath", "path", "target_file")
	return replacement{old, next, path, all}, ok && found
}

func normalizeEOL(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// Intersect the actual changes with the requested patch, including multiplicity.
// A mismatched or ambiguous precondition cannot justify claiming a whole file.
func constrainAdded(before string, added []attribution.AddedLine, edits []replacement) []attribution.AddedLine {
	if len(edits) == 0 {
		return added
	}
	before = normalizeEOL(before)
	expected := before
	for _, e := range edits {
		e.Old, e.New = normalizeEOL(e.Old), normalizeEOL(e.New)
		if e.Old == "" {
			if expected != "" {
				return matchDeclaredLines(before, added, edits)
			}
			expected = e.New
			continue
		}
		if !e.All && strings.Count(expected, e.Old) != 1 {
			return matchDeclaredLines(before, added, edits)
		}
		if e.All && !strings.Contains(expected, e.Old) {
			return matchDeclaredLines(before, added, edits)
		}
		if e.All && len(e.New) > len(e.Old) && strings.Count(expected, e.Old) > (maxBashFileSize-len(expected))/(len(e.New)-len(e.Old)) {
			return matchDeclaredLines(before, added, edits)
		}
		expected = strings.ReplaceAll(expected, e.Old, e.New)
		if len(expected) > maxBashFileSize {
			return matchDeclaredLines(before, added, edits)
		}
	}
	wanted := map[string]int{}
	for _, l := range attribution.ComputeAddedLines(before, expected) {
		wanted[attribution.NormalizeLine(l.Content)]++
	}
	return selectDeclared(added, wanted)
}

// Some tools locate a replacement by line number or ignore indentation.
// If exact replay fails, use the observed diff and the declared new lines
// to exclude unrelated concurrent manual changes.
func matchDeclaredLines(before string, added []attribution.AddedLine, edits []replacement) []attribution.AddedLine {
	wanted := map[string]int{}
	var original map[string]bool
editLoop:
	for _, edit := range edits {
		old, next := normalizeEOL(edit.Old), normalizeEOL(edit.New)
		// Duplicate inline substitutions ("32" -> "64") cannot be
		// matched as standalone lines. Require a corresponding preimage.
		if old != "" && next != "" && old != next && !strings.Contains(old, "\n") && !strings.Contains(next, "\n") && !edit.All && strings.Count(before, old) > 1 {
			if original == nil {
				original = map[string]bool{}
				for _, v := range strings.Split(before, "\n") {
					original[attribution.NormalizeLine(v)] = true
				}
			}
			for _, line := range added {
				if !strings.Contains(line.Content, next) {
					continue
				}
				previous := strings.Replace(line.Content, next, old, 1)
				if original[attribution.NormalizeLine(previous)] {
					wanted[attribution.NormalizeLine(line.Content)]++
					continue editLoop
				}
			}
		}
		for _, line := range attribution.ComputeAddedLines(old, next) {
			key := attribution.NormalizeLine(line.Content)
			if edit.All {
				wanted[key] = len(added)
			} else {
				wanted[key]++
			}
		}
	}
	return selectDeclared(added, wanted)
}

func selectDeclared(added []attribution.AddedLine, wanted map[string]int) []attribution.AddedLine {
	out := added[:0]
	for _, l := range added {
		k := attribution.NormalizeLine(l.Content)
		if wanted[k] > 0 {
			out = append(out, l)
			wanted[k]--
		}
	}
	return out
}

func generationBatch(cfg config.Config, root, branch string, lines []model.AISnapshotLine) *model.GenerationBatch {
	if !cfg.EnableGenerationTracking || len(lines) == 0 {
		return nil
	}
	name, email := gitutil.UserIdentity(root)
	b := &model.GenerationBatch{
		RepoName: gitutil.NormalizeRepoName(gitutil.RemoteURL(root), root), Branch: branch,
		EmployeeID: cfg.EmployeeID, AuthorName: name, AuthorEmail: email, GeneratedAt: time.Now().UTC(),
	}
	for i := range lines {
		var id [16]byte
		rand.Read(id[:])
		lines[i].GenerationID = hex.EncodeToString(id[:])
		b.IDs = append(b.IDs, lines[i].GenerationID)
	}
	return b
}

func addedFingerprints(fd attribution.FileDiff) map[string]bool {
	fps := make(map[string]bool, len(fd.AddedLines))
	for _, l := range fd.AddedLines {
		fps[attribution.Fingerprint(attribution.NormalizeLine(l.Content))] = true
	}
	return fps
}

func activeEvidence(root, branch string, meta gitutil.CommitMeta, fd attribution.FileDiff, lines []model.AISnapshotLine, stashes func() []string) []model.AISnapshotLine {
	if len(lines) == 0 {
		return nil
	}
	identity := fileIdentity(filepath.Join(root, fd.FilePath))
	var fps map[string]bool
	var held map[int64]bool
	oid := sync.OnceValue(func() string { return gitutil.BlobID(root, meta.SHA, fd.FilePath) })
	var staged = map[string]map[int]bool{}
	out := make([]model.AISnapshotLine, 0, len(lines))
	for _, l := range lines {
		if l.StagedBlob != "" {
			blob := oid()
			if blob == "" || blob == l.StagedBlob {
				continue
			}
			// A second hunk may have been staged after the edit. An unchanged
			// line from the pre-tool index cannot consume a newer snapshot.
			if fps == nil {
				fps = addedFingerprints(fd)
			}
			if !fps[l.Fingerprint] {
				if _, ok := staged[l.StagedBlob]; !ok {
					staged[l.StagedBlob] = gitutil.ChangedBlobLines(root, l.StagedBlob, blob)
				}
				if !staged[l.StagedBlob][l.LineNumber] {
					continue
				}
			}
		}
		// Atomic saves can replace the file even on a one-character edit.
		// A changed file identity alone says nothing about authorship.
		if l.FileIdentity != "" && identity != l.FileIdentity {
			if l.BaseBranch != "" && branch != l.BaseBranch {
				continue
			}
			// On the same branch a stash can also separate two edits.
			// Limit fuzzy matching only for evidence actually in that stash.
			if held == nil {
				held = stashMatches(root, l.FilePath, stashes(), lines)
			}
			if held[l.ID] {
				if fps == nil {
					fps = addedFingerprints(fd)
				}
				if !fps[l.Fingerprint] {
					continue
				}
			}
		}
		out = append(out, l)
	}
	return out
}

func (p ParsedHookInput) fileEdits(cwd, abs string) []replacement {
	var result []replacement
	for _, e := range p.Edits {
		if (e.Path == "" && len(p.FilePaths) == 1) || (e.Path != "" && resolveAbsPath(cwd, e.Path) == abs) {
			result = append(result, e)
		}
	}
	return result
}

// Preserve exact matches in a recent stash when cleaning pending files.
func stashedEvidence(st *store.Store, root, path string, refs []string) bool {
	if len(refs) == 0 {
		return false
	}
	snaps, err := st.GetAISnapshots(root, path)
	if err != nil {
		return true
	}
	return len(stashMatches(root, path, refs, snaps)) != 0
}

func stashMatches(root, path string, refs []string, snaps []model.AISnapshotLine) map[int64]bool {
	matches := map[int64]bool{}
	for _, ref := range refs {
		text, err := gitutil.BaselineFile(root, ref, path, maxBashFileSize)
		if err != nil || text == "" {
			continue
		}
		lines := strings.Split(text, "\n")
		for _, s := range snaps {
			if s.LineNumber > 0 && s.LineNumber <= len(lines) && attribution.NormalizeLine(lines[s.LineNumber-1]) == s.Normalized {
				matches[s.ID] = true
			}
		}
	}
	return matches
}

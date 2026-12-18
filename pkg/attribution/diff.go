package attribution

import (
	"strconv"
	"strings"
)

// AddedLine represents a single added line in a file with its 1-based line number.
type AddedLine struct {
	LineNumber int
	Content    string
}

// Replacement identifies a zero-context hunk which replaced existing lines.
type Replacement struct {
	OldStart, OldCount, NewStart, NewCount int
}

// FileDiff represents the parsed diff for a single file.
type FileDiff struct {
	FilePath     string
	OldFilePath  string // Non-empty when Git detected a file rename (`rename from ...`)
	AddedLines   []AddedLine
	DeletedCount int
	Replacements []Replacement
	IsBinary     bool
}

// ParseUnifiedDiff parses standard git unified diff output (e.g., `git diff -U0` or `git show --unified=0`).
func ParseUnifiedDiff(raw string) []FileDiff {
	var result []FileDiff
	var current *FileDiff
	newLineNum := 0
	inHunk := false
	remergeConflict := false

	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			if current != nil {
				result = append(result, *current)
			}
			current = &FileDiff{}
			remergeConflict = false
			inHunk = false
			// Fallback path extraction from `diff --git a/foo b/foo`
			if path := extractDiffGitPath(line); path != "" {
				current.FilePath = path
			}
			continue
		}
		if current == nil {
			continue
		}
		if strings.HasPrefix(line, "remerge CONFLICT ") {
			remergeConflict = true
			continue
		}
		if strings.HasPrefix(line, "Binary files ") || strings.HasPrefix(line, "GIT binary patch") {
			current.IsBinary = true
			inHunk = false
			continue
		}
		if strings.HasPrefix(line, "rename from ") {
			current.OldFilePath = unquoteGitPath(strings.TrimSpace(strings.TrimPrefix(line, "rename from ")))
			continue
		}
		if strings.HasPrefix(line, "rename to ") {
			current.FilePath = unquoteGitPath(strings.TrimSpace(strings.TrimPrefix(line, "rename to ")))
			continue
		}
		if !inHunk && strings.HasPrefix(line, "+++ ") {
			p := strings.TrimPrefix(line, "+++ ")
			p = strings.TrimSpace(p)
			if p == "/dev/null" {
				// File deleted; keep path from diff --git header
			} else {
				p = unquoteGitPath(p)
				p = strings.TrimPrefix(p, "b/")
				current.FilePath = p
			}
			continue
		}
		if !inHunk && strings.HasPrefix(line, "--- ") {
			continue
		}
		if strings.HasPrefix(line, "@@ ") {
			// Format: @@ -oldStart,oldCount +newStart,newCount @@
			if start, ok := parseHunkNewStart(line); ok {
				newLineNum = start
				inHunk = true
				fields := strings.Fields(line)
				if len(fields) >= 4 {
					old, n := hunkRange(fields[1])
					_, m := hunkRange(fields[2])
					if old > 0 && n > 0 && m > 0 {
						current.Replacements = append(current.Replacements, Replacement{old, n, start, m})
					}
				}
			}
			continue
		}
		if !inHunk {
			continue
		}
		if strings.HasPrefix(line, "+") {
			current.AddedLines = append(current.AddedLines, AddedLine{
				LineNumber: newLineNum,
				Content:    line[1:],
			})
			newLineNum++
		} else if strings.HasPrefix(line, "-") {
			// Conflict markers in a reconstructed merge were never source lines.
			if !remergeConflict || !isConflictMarker(line[1:]) {
				current.DeletedCount++
			}
		} else if strings.HasPrefix(line, " ") {
			newLineNum++
		}
		// `\ No newline at end of file` is ignored
	}
	if current != nil {
		result = append(result, *current)
	}
	return result
}

func isConflictMarker(line string) bool {
	if len(line) < 7 || !strings.ContainsRune("<=>|", rune(line[0])) {
		return false
	}
	n := 0
	for n < len(line) && line[n] == line[0] {
		n++
	}
	return n >= 7 && (n == len(line) || line[n] == ' ')
}

func extractDiffGitPath(line string) string {
	rest := strings.TrimPrefix(line, "diff --git ")
	// Handle quoted paths or standard `a/path b/path`
	idx := strings.Index(rest, " b/")
	if idx >= 0 {
		return unquoteGitPath(rest[idx+3:])
	}
	parts := strings.Fields(rest)
	if len(parts) >= 2 {
		return strings.TrimPrefix(unquoteGitPath(parts[len(parts)-1]), "b/")
	}
	return ""
}

func unquoteGitPath(p string) string {
	if len(p) >= 2 && p[0] == '"' && p[len(p)-1] == '"' {
		if u, err := strconv.Unquote(p); err == nil {
			return u
		}
	}
	return p
}

func hunkRange(field string) (int, int) {
	start, count, hasCount := strings.Cut(strings.TrimLeft(field, "-+"), ",")
	n, _ := strconv.Atoi(start)
	if !hasCount {
		return n, 1
	}
	m, _ := strconv.Atoi(count)
	return n, m
}

func parseHunkNewStart(line string) (int, bool) {
	plusIdx := strings.Index(line, " +")
	if plusIdx < 0 {
		return 0, false
	}
	rest := line[plusIdx+2:]
	endIdx := strings.IndexAny(rest, ", ")
	if endIdx < 0 {
		endIdx = len(rest)
	}
	n, err := strconv.Atoi(rest[:endIdx])
	if err != nil {
		return 0, false
	}
	return n, true
}

// ComputeAddedLines computes the lines added or modified in `after` relative to `before`,
// returning their 1-based line numbers in `after`.
// Uses prefix/suffix trimming + LCS on the changed middle region to stay fast on large files.
func ComputeAddedLines(before, after string) []AddedLine {
	return computeChanges(before, after, nil)
}

// LineChanges returns the same LCS edit script as ComputeAddedLines, including
// 1-based positions of surviving old lines. Missing positions were removed.
func LineChanges(before, after string) ([]AddedLine, map[int]int) {
	kept := make(map[int]int)
	return computeChanges(before, after, kept), kept
}

func computeChanges(before, after string, kept map[int]int) []AddedLine {
	oldLines := splitLines(before)
	newLines := splitLines(after)

	if len(oldLines) == 0 {
		out := make([]AddedLine, 0, len(newLines))
		for i, l := range newLines {
			out = append(out, AddedLine{LineNumber: i + 1, Content: l})
		}
		return out
	}

	// Trim common prefix
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		if kept != nil {
			kept[prefix+1] = prefix + 1
		}
		prefix++
	}
	// Trim common suffix
	oldEnd := len(oldLines)
	newEnd := len(newLines)
	for oldEnd > prefix && newEnd > prefix && oldLines[oldEnd-1] == newLines[newEnd-1] {
		if kept != nil {
			kept[oldEnd] = newEnd
		}
		oldEnd--
		newEnd--
	}

	oldMid := oldLines[prefix:oldEnd]
	newMid := newLines[prefix:newEnd]

	if len(newMid) == 0 {
		return nil
	}
	if len(oldMid) == 0 {
		out := make([]AddedLine, 0, len(newMid))
		for i, l := range newMid {
			out = append(out, AddedLine{LineNumber: prefix + i + 1, Content: l})
		}
		return out
	}

	// If middle region is huge, fall back to multiset difference to keep hook latency <30ms.
	if len(oldMid)*len(newMid) > 2_000_000 {
		return fallbackAddedLines(oldMid, newMid, prefix, kept)
	}

	// Standard LCS DP table
	m, n := len(oldMid), len(newMid)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if oldMid[i] == newMid[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	var added []AddedLine
	i, j := 0, 0
	for i < m && j < n {
		if oldMid[i] == newMid[j] {
			if kept != nil {
				kept[prefix+i+1] = prefix + j + 1
			}
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			i++
		} else {
			added = append(added, AddedLine{
				LineNumber: prefix + j + 1,
				Content:    newMid[j],
			})
			j++
		}
	}
	for j < n {
		added = append(added, AddedLine{
			LineNumber: prefix + j + 1,
			Content:    newMid[j],
		})
		j++
	}
	return added
}

func fallbackAddedLines(oldMid, newMid []string, prefix int, kept map[int]int) []AddedLine {
	counts := make(map[string][]int, len(oldMid))
	for i, l := range oldMid {
		counts[l] = append(counts[l], prefix+i+1)
	}
	var added []AddedLine
	for idx, l := range newMid {
		if positions := counts[l]; len(positions) > 0 {
			if kept != nil {
				kept[positions[0]] = prefix + idx + 1
			}
			counts[l] = positions[1:]
		} else {
			added = append(added, AddedLine{
				LineNumber: prefix + idx + 1,
				Content:    l,
			})
		}
	}
	return added
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

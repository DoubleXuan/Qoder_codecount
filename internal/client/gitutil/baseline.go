package gitutil

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"qoder-codecount/pkg/attribution"
)

// BaselineHead distinguishes an unborn branch from a failed Git command.
func BaselineHead(root string) (string, error) {
	raw, err := runGit(root, "", "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	return strings.TrimSpace(raw), err
}

// DirtyPaths uses NUL-terminated status so filenames are compared verbatim.
// Include both sides of a rename: the old path may hold attribution evidence.
func DirtyPaths(root string) (map[string]bool, error) {
	raw, err := runGit(root, "", "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	rows := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
	for i := 0; i < len(rows) && rows[i] != ""; i++ {
		row := rows[i]
		if len(row) < 4 || row[2] != ' ' {
			return nil, fmt.Errorf("unexpected git status entry")
		}
		paths[row[3:]] = true
		if row[0] == 'R' || row[0] == 'C' || row[1] == 'R' || row[1] == 'C' {
			i++
			if i >= len(rows) || rows[i] == "" {
				return nil, fmt.Errorf("missing git status rename source")
			}
			paths[rows[i]] = true
		}
	}
	return paths, nil
}

// StagedBlobs captures staged changes as immutable object IDs. A deleted path
// maps to the empty string. Disable rename detection to retain both paths.
func StagedBlobs(root string) (map[string]string, error) {
	raw, err := runGit(root, "", "diff", "--cached", "--raw", "--no-abbrev", "--no-renames", "--no-ext-diff", "--ignore-submodules=none", "-z", "--")
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	rows := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
	for i := 0; i < len(rows) && rows[i] != ""; i += 2 {
		fields := strings.Fields(rows[i])
		if len(fields) != 5 || i+1 >= len(rows) || rows[i+1] == "" || fields[4] == "U" {
			return nil, fmt.Errorf("unexpected or unmerged git index entry")
		}
		oid := fields[3]
		if strings.Trim(oid, "0") == "" {
			oid = ""
		}
		out[rows[i+1]] = oid
	}
	return out, nil
}

// BaselineFile resolves a path in the captured tree, not the current HEAD.
// A missing path is an empty pre-image; an unreadable blob is an error.
func BaselineFile(root, tree, path string, limit int) (string, error) {
	if tree == "" { // unborn branch
		return "", nil
	}
	out, err := runGit(root, "", "ls-tree", "-z", "-l", "--full-tree", tree, "--", ":(literal)"+path)
	if err != nil || out == "" {
		return "", err
	}
	meta, _, ok := strings.Cut(out, "\t")
	fields := strings.Fields(meta)
	if !ok || len(fields) != 4 || fields[1] != "blob" {
		return "", fmt.Errorf("expected a git baseline blob")
	}
	// ls-tree -l already supplied the object size, so no cat-file -s
	// round trip is needed for each file in a stash or a shell baseline.
	return readSizedBlob(root, fields[2], fields[3], limit)
}

func BaselineBlob(root, oid string, limit int) (string, error) {
	if oid == "" {
		return "", nil
	}
	out, err := runGit(root, "", "cat-file", "-s", oid)
	if err != nil {
		return "", err
	}
	return readSizedBlob(root, oid, strings.TrimSpace(out), limit)
}

func readSizedBlob(root, oid, rawSize string, limit int) (string, error) {
	size, err := strconv.ParseInt(rawSize, 10, 64)
	if err != nil || size < 0 || size > int64(limit) {
		return "", fmt.Errorf("invalid or oversized git baseline blob")
	}
	return runGit(root, "", "cat-file", "blob", oid)
}

func BlobID(root, sha, path string) string {
	raw, _ := runGit(root, "", "rev-parse", "--verify", "--quiet", sha+":"+path)
	return strings.TrimSpace(raw)
}

// ChangedBlobLines compares immutable index and commit objects, never HEAD
// or the current file, which may have moved on by the time the hook runs.
func ChangedBlobLines(root, old, new string) map[int]bool {
	raw, err := runGit(root, "", "diff", "--no-color", "--no-ext-diff", "--no-textconv", "-U0", old, new)
	if err != nil {
		return nil
	}
	changed := map[int]bool{}
	for _, fd := range attribution.ParseUnifiedDiff(raw) {
		for _, l := range fd.AddedLines {
			changed[l.LineNumber] = true
		}
	}
	return changed
}

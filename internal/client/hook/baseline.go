package hook

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"qoder-codecount/internal/client/gitutil"
	"qoder-codecount/internal/client/store"
)

// The empty path marks a complete, paired capture. Pin HEAD for paths that
// were clean at capture time, and never treat an unreadable dirty file as clean.
type worktreeBaseline struct {
	Head       string
	Branch     string
	Unreadable map[string]bool   `json:",omitempty"`
	Staged     map[string]string // nil when the index was not captured
}

func decodeBaseline(raw string) (worktreeBaseline, bool) {
	var b *worktreeBaseline
	if err := json.Unmarshal([]byte(raw), &b); err != nil || b == nil {
		return worktreeBaseline{}, false
	}
	return *b, true
}

func captureWorktree(ctx gitutil.RepoContext, save func(path, content string) error) (worktreeBaseline, error) {
	root := ctx.RepoRoot
	b := worktreeBaseline{Head: ctx.Head, Branch: ctx.Branch, Unreadable: map[string]bool{}}
	dirty, err := gitutil.DirtyPaths(root)
	if err != nil {
		return b, err
	}
	for path := range dirty {
		content, err := readToolFile(filepath.Join(root, filepath.FromSlash(path)))
		if err != nil && !os.IsNotExist(err) {
			b.Unreadable[path] = true
			continue
		}
		if err := save(path, content); err != nil {
			return b, err
		}
	}
	b.Staged, _ = gitutil.StagedBlobs(root)
	marker, err := json.Marshal(b)
	if err != nil {
		return b, err
	}
	return b, save("", string(marker))
}

func readToolFile(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > maxBashFileSize {
		return "", errors.New("not a small regular source file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBashFileSize+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxBashFileSize || isBinaryContent(data) {
		return "", errors.New("oversized or binary source file")
	}
	return string(data), nil
}

func (b worktreeBaseline) cleanFile(root, path string) (string, bool) {
	if b.Unreadable[path] {
		return "", false
	}
	content, err := gitutil.BaselineFile(root, b.Head, path, maxBashFileSize)
	return content, err == nil && !isBinaryContent([]byte(content))
}

func (b worktreeBaseline) current(ctx gitutil.RepoContext) bool {
	return b.Head == ctx.Head && (b.Branch == "" || b.Branch == ctx.Branch)
}

func (b worktreeBaseline) edit(path string) editBase {
	return editBase{Head: b.Head, Branch: b.Branch, Staged: b.Staged[path]}
}

func turnFileBaseline(st *store.Store, ctx gitutil.RepoContext, session, path string, base *editBase) (string, bool, error) {
	root := ctx.RepoRoot
	if session == "" || !st.CanUseTurnBaseline(root, session, path) {
		return "", false, nil
	}
	marker, found, err := st.GetTurnSnapshot(root, session, "")
	if err != nil || !found {
		return "", false, err
	}
	b, valid := decodeBaseline(marker)
	if !valid || !b.current(ctx) {
		return "", false, nil
	}
	base.Head, base.Branch, base.Staged = b.Head, b.Branch, b.Staged[path]
	if content, found, err := st.GetTurnSnapshot(root, session, path); found || err != nil {
		return content, found, err
	}
	content, usable := b.cleanFile(root, path)
	return content, usable, nil
}

// Scope caches to one hook invocation. MultiEdit may span nested repositories.
type editContexts map[string]gitutil.RepoContext

func (cache editContexts) toolFile(cwd, path string) (ctx gitutil.RepoContext, rel, abs string, ok bool) {
	abs = resolveAbsPath(cwd, path)
	dir := filepath.Dir(abs)
	ctx, found := cache[dir]
	var err error
	if !found {
		ctx, err = gitutil.ResolveRepoContext(dir)
		if err != nil {
			ctx, err = gitutil.ResolveRepoContext(cwd)
			if err != nil {
				return ctx, "", "", false
			}
		}
		cache[dir] = ctx
	}
	rel, err = gitutil.RelPath(ctx.RepoRoot, abs)
	return ctx, rel, abs, err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../")
}

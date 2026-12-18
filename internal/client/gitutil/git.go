package gitutil

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// CommitMeta contains metadata extracted from a Git commit.
type CommitMeta struct {
	SHA         string
	ParentSHAs  []string
	AuthorName  string
	AuthorEmail string
	CommittedAt time.Time
	Subject     string
	PickTrailer string
}

// CleanGitEnv returns os.Environ() with all repository-binding Git environment variables
// removed so commands with cmd.Dir or background multi-repo workers never accidentally query
// a parent hook's GIT_DIR / worktree.
func CleanGitEnv() []string {
	raw := os.Environ()
	env := make([]string, 0, len(raw)+1)
	for _, entry := range raw {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
			"GIT_PREFIX", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_QUARANTINE_PATH":
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GIT_OPTIONAL_LOCKS=0")
}

type gitCommandError struct {
	error
	stderr string
}

func (e *gitCommandError) Unwrap() error { return e.error }

func runGitTimeout(timeout time.Duration, dir string, stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	fullArgs := append([]string{"-c", "core.quotepath=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	configureSubprocess(cmd)
	if dir != "" {
		cmd.Dir = dir
		cmd.Env = CleanGitEnv()
	} else {
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		return "", &gitCommandError{fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, msg), msg}
	}
	return stdout.String(), nil
}

func runGit(dir string, stdin string, args ...string) (string, error) {
	return runGitTimeout(15*time.Second, dir, stdin, args...)
}

// RepoContext holds repository paths and branch resolved in a single `git rev-parse` subprocess.
type RepoContext struct {
	RepoRoot string
	GitDir   string
	Head     string
	Branch   string
}

// ResolveRepoContext resolves RepoRoot, GitDir, and CurrentBranch in one `git rev-parse` call
// to minimize subprocess creation overhead on Windows.
func ResolveRepoContext(dir string) (RepoContext, error) {
	d := filepath.FromSlash(dir)
	// --git-dir also works on older Git. Resolve its relative output
	// against the subprocess directory, including in linked worktrees.
	out, err := runGit(d, "", "rev-parse", "--show-toplevel", "--git-dir", "HEAD", "--abbrev-ref", "HEAD")
	if err != nil {
		// Unborn HEAD, or an older Git that cannot combine these arguments.
		root, rErr := RepoRoot(dir)
		if rErr != nil {
			return RepoContext{}, rErr
		}
		gd, _ := GitDir(root)
		head, err := BaselineHead(root)
		if err != nil {
			return RepoContext{}, err
		}
		return RepoContext{
			RepoRoot: root,
			GitDir:   gd,
			Head:     head,
			Branch:   CurrentBranch(root),
		}, nil
	}
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(out, "\r\n", "\n")), "\n")
	if len(lines) < 4 {
		return RepoContext{}, fmt.Errorf("unexpected rev-parse output")
	}
	gitDir := filepath.FromSlash(lines[1])
	if !filepath.IsAbs(gitDir) {
		gitDir, err = filepath.Abs(filepath.Join(d, gitDir))
		if err != nil {
			return RepoContext{}, err
		}
	}
	return RepoContext{
		RepoRoot: CanonicalPath(strings.TrimSpace(lines[0])),
		GitDir:   filepath.Clean(gitDir),
		Head:     strings.TrimSpace(lines[2]),
		Branch:   strings.TrimSpace(lines[3]),
	}, nil
}

// RepoRoot returns a canonicalized top-level Git repository directory path for dir.
// Uses forward slashes and uppercase Windows drive letters so paths from Node.js/VSCode (c:\...)
// and Git Bash / cmd.exe (C:/...) always produce the exact same SQLite key.
func RepoRoot(dir string) (string, error) {
	out, err := runGit(dir, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(out)
	return CanonicalPath(p), nil
}

// CanonicalPath resolves symlinks (walking up to the nearest existing ancestor if subdirs don't exist yet),
// preserves OS-native path separators (for 100% compatibility with existing local.db records),
// and normalizes Windows drive letter casing (e.g. "c:\foo" -> "C:\foo").
func CanonicalPath(p string) string {
	clean := filepath.Clean(filepath.FromSlash(p))
	resolved := evalSymlinksBestEffort(clean)
	if len(resolved) >= 2 && resolved[1] == ':' && resolved[0] >= 'a' && resolved[0] <= 'z' {
		resolved = strings.ToUpper(resolved[:1]) + resolved[1:]
	}
	return resolved
}

func evalSymlinksBestEffort(p string) string {
	cur := p
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// GitDir returns the absolute .git directory (works for worktrees and submodules).
func GitDir(dir string) (string, error) {
	d := filepath.FromSlash(dir)
	out, err := runGit(d, "", "rev-parse", "--absolute-git-dir")
	if err != nil || strings.TrimSpace(out) == "--absolute-git-dir" {
		// Fallback for older git versions
		out, err = runGit(d, "", "rev-parse", "--git-dir")
		if err != nil {
			return "", err
		}
		p := strings.TrimSpace(out)
		if !filepath.IsAbs(p) {
			p = filepath.Join(d, p)
		}
		return filepath.Clean(p), nil
	}
	return filepath.Clean(strings.TrimSpace(out)), nil
}

// RelPath converts an absolute or working-dir-relative file path to a repo-relative forward-slash path.
func RelPath(repoRoot, filePath string) (string, error) {
	canonRepo := CanonicalPath(repoRoot)
	abs := filePath
	if !filepath.IsAbs(filepath.FromSlash(abs)) {
		abs = filepath.Join(filepath.FromSlash(canonRepo), filepath.FromSlash(abs))
	}
	canonFile := CanonicalPath(abs)
	rel, err := filepath.Rel(filepath.FromSlash(canonRepo), filepath.FromSlash(canonFile))
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

// RemoteURL returns the origin remote URL (or empty string if none).
func RemoteURL(repoRoot string) string {
	out, err := runGit(repoRoot, "", "config", "--get", "remote.origin.url")
	if err != nil {
		return ""
	}
	raw := strings.TrimSpace(out)
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		u.User, u.RawQuery, u.Fragment, u.ForceQuery = nil, "", "", false
		return u.String()
	}
	return raw
}

// NormalizeRepoName extracts a clean "group/repo" identifier from a Git remote URL or falls back to directory name.
func NormalizeRepoName(remoteURL, repoRoot string) string {
	raw := strings.TrimSpace(remoteURL)
	if raw == "" {
		return filepath.Base(repoRoot)
	}
	raw = strings.TrimSuffix(raw, ".git")
	// Handle SCP-style SSH URL: git@gitlab.internal:group/sub/repo
	if !strings.Contains(raw, "://") && strings.Contains(raw, ":") {
		parts := strings.SplitN(raw, ":", 2)
		return strings.TrimPrefix(parts[1], "/")
	}
	if u, err := url.Parse(raw); err == nil && u.Path != "" {
		return strings.TrimPrefix(u.Path, "/")
	}
	return filepath.Base(repoRoot)
}

// CurrentBranch returns the current branch name or "HEAD" when detached.
func CurrentBranch(repoRoot string) string {
	out, err := runGit(repoRoot, "", "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// CommitInfo returns metadata for a commit SHA (or "HEAD").
func CommitInfo(repoRoot, rev string) (CommitMeta, error) {
	// %H: full hash, %P: parent hashes, %an: author name, %ae: author email, %cI: committer ISO-8601, %s: subject
	out, err := runGit(repoRoot, "", "show", "-s", "--format=%H%n%P%n%an%n%ae%n%cI%n%s%n%b", rev)
	if err != nil {
		return CommitMeta{}, err
	}
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	if len(lines) < 6 {
		return CommitMeta{}, fmt.Errorf("unexpected git show output")
	}
	var parents []string
	if p := strings.TrimSpace(lines[1]); p != "" {
		parents = strings.Fields(p)
	}
	ts, err := time.Parse(time.RFC3339, strings.TrimSpace(lines[4]))
	if err != nil {
		ts = time.Now()
	}
	// The final -x trailer can survive when CHERRY_PICK_HEAD is unavailable.
	// Never upload the body or treat an arbitrary message as a revision name.
	trailer := ""
	for _, line := range lines[6:] {
		candidate, ok := strings.CutPrefix(strings.TrimSpace(line), "(cherry picked from commit ")
		sha, closed := strings.CutSuffix(candidate, ")")
		if ok && closed && (len(sha) == 40 || len(sha) == 64) && strings.Trim(sha, "0123456789abcdef") == "" {
			trailer = sha
		}
	}
	return CommitMeta{
		PickTrailer: trailer,
		SHA:         strings.TrimSpace(lines[0]),
		ParentSHAs:  parents,
		AuthorName:  strings.TrimSpace(lines[2]),
		AuthorEmail: strings.TrimSpace(lines[3]),
		CommittedAt: ts,
		Subject:     strings.TrimSpace(lines[5]),
	}, nil
}

// CommitDiff reconstructs two-parent merges so only edits beyond Git’s automatic merge are attributed.
// Older Git versions cannot reconstruct merges. Never use a first-parent
// diff here, which would count the entire side branch a second time.
func CommitDiff(repoRoot string, meta CommitMeta) (string, error) {
	args := []string{"-c", "diff.renameLimit=200", "show", "--format=", "--unified=0", "--no-color", "--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", "-M"}
	if len(meta.ParentSHAs) > 2 {
		return "", nil
	}
	if len(meta.ParentSHAs) == 2 {
		args = append(args, "--remerge-diff")
	}
	raw, err := runGit(repoRoot, "", append(args, meta.SHA, "--")...)
	if err != nil && len(meta.ParentSHAs) == 2 {
		// Inspect stderr, not the command string (which includes the flag).
		if failed, ok := err.(*gitCommandError); ok && strings.Contains(failed.stderr, "remerge-diff") {
			return "", nil
		}
	}
	return raw, err
}

// PatchIDFromDiff computes Git's stable patch-id directly from an already-fetched diff string,
// avoiding spawning a second `git show` subprocess during post-commit.
func PatchIDFromDiff(repoRoot, rawDiff string) string {
	if strings.TrimSpace(rawDiff) == "" || len(rawDiff) > 2*1024*1024 {
		return ""
	}
	out, err := runGitTimeout(2*time.Second, repoRoot, rawDiff, "patch-id", "--stable")
	if err != nil {
		return ""
	}
	fields := strings.Fields(out)
	if len(fields) > 0 {
		return fields[0]
	}
	return ""
}

// DirtySpecificFiles checks ONLY the given repo-relative paths using `-- <paths...>`,
// avoiding a full-repository directory walk during post-commit on Windows NTFS while still
// detecting files unstaged back to untracked (`??`) via `git rm --cached`.
func DirtySpecificFiles(repoRoot string, relPaths []string) (map[string]bool, error) {
	dirty := make(map[string]bool)
	if len(relPaths) == 0 {
		return dirty, nil
	}
	const batchSize = 64
	for start := 0; start < len(relPaths); start += batchSize {
		end := start + batchSize
		if end > len(relPaths) {
			end = len(relPaths)
		}
		args := make([]string, 0, 5+end-start)
		args = append(args, "status", "--porcelain=v1", "-z", "-uall", "--")
		args = append(args, relPaths[start:end]...)
		raw, err := runGitTimeout(3*time.Second, repoRoot, "", args...)
		if err != nil {
			return nil, err
		}
		rows := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
		for i := 0; i < len(rows) && rows[i] != ""; i++ {
			row := rows[i]
			if len(row) < 4 || row[2] != ' ' {
				continue
			}
			dirty[filepath.ToSlash(row[3:])] = true
			if row[0] == 'R' || row[0] == 'C' || row[1] == 'R' || row[1] == 'C' {
				i++
				if i < len(rows) && rows[i] != "" {
					dirty[filepath.ToSlash(rows[i])] = true
				}
			}
		}
	}
	return dirty, nil
}

// UserEmail returns the configured git user.email.
func UserEmail(repoRoot string) string {
	out, err := runGit(repoRoot, "", "config", "--get", "user.email")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// DetectLocalRewrite checks the last commit and preceding resets using a
// single reflog read. Normally the final two entries suffice. Expand the
// window when a long subject or reset chain crosses its beginning.
func DetectLocalRewrite(repoRoot, gitDir, newSHA, parentSHA string) (string, []string) {
	if newSHA == "" || gitDir == "" {
		return "", nil
	}
	f, err := os.Open(filepath.Join(gitDir, "logs", "HEAD"))
	if err != nil {
		return "", nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", nil
	}
	var rawLines []string
	for size := int64(8192); ; size *= 2 {
		n := min(size, info.Size())
		data := make([]byte, n)
		if _, err := f.ReadAt(data, info.Size()-n); err != nil {
			return "", nil
		}
		rawLines = strings.Split(strings.TrimSpace(string(data)), "\n")
		if n == info.Size() {
			break
		}
		// Drop a possibly incomplete first entry. Stop as soon as the
		// complete entries contain a boundary before the reset chain.
		rawLines = rawLines[1:]
		boundary := false
		for i := len(rawLines) - 2; i >= 0; i-- {
			_, msg, ok := strings.Cut(rawLines[i], "\t")
			if ok && !strings.HasPrefix(strings.TrimSpace(msg), "reset:") {
				boundary = true
				break
			}
		}
		if boundary {
			break
		}
	}

	type reflogEntry struct {
		oldSHA string
		newSHA string
		msg    string
	}
	parseLine := func(line string) (reflogEntry, bool) {
		tabIdx := strings.IndexByte(line, '\t')
		if tabIdx < 0 {
			return reflogEntry{}, false
		}
		fields := strings.Fields(line[:tabIdx])
		if len(fields) < 2 {
			return reflogEntry{}, false
		}
		return reflogEntry{
			oldSHA: fields[0],
			newSHA: fields[1],
			msg:    strings.TrimSpace(line[tabIdx+1:]),
		}, true
	}

	// Walk backwards from the most recent reflog entry
	idx := len(rawLines) - 1
	// Skip the commit entry we just created
	if e, ok := parseLine(rawLines[idx]); ok && e.newSHA == newSHA {
		if e.oldSHA != "" && e.oldSHA != newSHA && !strings.HasPrefix(e.oldSHA, "00000000") && strings.HasPrefix(e.msg, "commit (amend):") {
			return "amend", []string{e.oldSHA}
		}
		idx--
	}
	if parentSHA == "" || len(rawLines) < 2 {
		return "", nil
	}

	expectedTarget := parentSHA
	seen := make(map[string]struct{})
	var squashed []string

	// Follow one or more consecutive `reset:` entries that moved HEAD to expectedTarget
	for idx >= 0 {
		e, ok := parseLine(rawLines[idx])
		if !ok {
			break
		}
		if e.newSHA != expectedTarget || !strings.HasPrefix(e.msg, "reset:") {
			break
		}
		if e.oldSHA != "" && e.oldSHA != e.newSHA && !strings.HasPrefix(e.oldSHA, "00000000") {
			// List commits reachable from e.oldSHA but not from e.newSHA (only when resetting backwards)
			if out, err := runGit(repoRoot, "", "rev-list", e.newSHA+".."+e.oldSHA); err == nil {
				for _, sha := range strings.Fields(out) {
					if _, dup := seen[sha]; !dup {
						seen[sha] = struct{}{}
						squashed = append(squashed, sha)
					}
				}
			}
		}
		expectedTarget = e.oldSHA
		idx--
	}

	if len(squashed) == 0 {
		return "", nil
	}
	return "reset-squash", squashed
}

// CommitObjectExists reports whether `sha` exists as a commit object in `repoRoot`'s object database.
func CommitObjectExists(repoRoot, sha string) bool {
	if sha == "" {
		return false
	}
	_, err := runGitTimeout(2*time.Second, repoRoot, "", "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// IsShallowRepo reports whether `repoRoot` is a shallow clone (or true if unknown on error).
func IsShallowRepo(repoRoot string) bool {
	out, err := runGitTimeout(2*time.Second, repoRoot, "", "rev-parse", "--is-shallow-repository")
	if err != nil {
		return true
	}
	return strings.TrimSpace(out) == "true"
}

// IsCommitReachableFromAnyRef checks definitively (without commit-date cutoffs) whether `sha`
// is reachable from any local branch (`refs/heads/*`) or remote-tracking branch (`refs/remotes/*`).
// On timeout, missing object, or Git error, it conservatively returns true so a live commit is never falsely superseded (#4).
func IsCommitReachableFromAnyRef(repoRoot, sha string) bool {
	if sha == "" {
		return false
	}
	if !CommitObjectExists(repoRoot, sha) {
		return true
	}
	out, err := runGitTimeout(5*time.Second, repoRoot, "", "for-each-ref", "--count=1", "--contains", sha, "--format=%(refname)", "refs/heads", "refs/remotes")
	if err != nil {
		return true
	}
	return strings.TrimSpace(out) != ""
}

// FindOrphanedCommits verifies reachability first. Only load parent data
// for missing objects, where it is needed to prove repository lineage.
func FindOrphanedCommits(repoRoot string, candidates []string, parents func(string) []string) []string {
	if len(candidates) == 0 {
		return nil
	}
	// Confirm repoRoot resolves to itself (guards against moved/replaced directories or worktree mismatches).
	actualRoot, err := RepoRoot(repoRoot)
	if err != nil || actualRoot != CanonicalPath(repoRoot) {
		return nil
	}

	reachable := make(map[string]struct{}, 256)

	// Fast path 1 (~2ms): check the last 200 commits on HEAD (covers 99% of normal single-branch commits).
	outHead, err := runGitTimeout(2*time.Second, repoRoot, "", "rev-list", "--max-count=200", "HEAD")
	if err != nil {
		return nil
	}
	for _, sha := range strings.Fields(outHead) {
		reachable[sha] = struct{}{}
	}

	var unchecked []string
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if _, ok := reachable[c]; !ok {
			unchecked = append(unchecked, c)
		}
	}
	if len(unchecked) == 0 {
		return nil
	}

	// Fast path 2: bulk recent commit walk across all local & remote branches as a quick pre-filter ONLY.
	if out, err := runGitTimeout(5*time.Second, repoRoot, "", "rev-list", "--branches", "--remotes", "--since=30.days.ago"); err == nil {
		for _, sha := range strings.Fields(out) {
			reachable[sha] = struct{}{}
		}
	}

	shallowChecked := false
	isShallow := false
	var orphaned []string
	for _, c := range unchecked {
		if _, ok := reachable[c]; ok {
			continue
		}
		if CommitObjectExists(repoRoot, c) {
			out, err := runGitTimeout(5*time.Second, repoRoot, "", "for-each-ref", "--count=1", "--contains", c, "--format=%(refname)", "refs/heads", "refs/remotes")
			if err == nil && strings.TrimSpace(out) == "" {
				orphaned = append(orphaned, c)
			}
			continue
		}
		// If the commit object itself is absent, only retire it when this is a non-shallow repo
		// AND at least one of its parent commits still exists in this object DB (proving same repo after git gc),
		// never when the directory was replaced by a different repository!
		if !shallowChecked {
			shallowChecked = true
			isShallow = IsShallowRepo(repoRoot)
		}
		if isShallow {
			continue
		}
		sameLineage := false
		for _, p := range parents(c) {
			if CommitObjectExists(repoRoot, p) {
				sameLineage = true
				break
			}
		}
		if sameLineage {
			orphaned = append(orphaned, c)
		}
	}
	return orphaned
}

func UserIdentity(root string) (name, email string) {
	raw, _ := runGit(root, "", "config", "-z", "--get-regexp", `^user\.(name|email)$`)
	for _, pair := range strings.Split(raw, "\x00") {
		key, value, _ := strings.Cut(pair, "\n")
		switch key {
		case "user.name":
			name = value
		case "user.email":
			email = value
		}
	}
	return
}

// RevertedCommit checks the standard trailer of a revert being reverted.
func RevertedCommit(root, rev string) string {
	body, err := runGit(root, "", "show", "-s", "--format=%B", rev)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(body, "\n") {
		if v, ok := strings.CutPrefix(line, "This reverts commit "); ok {
			sha := strings.TrimSuffix(v, ".")
			if (len(sha) == 40 || len(sha) == 64) && strings.Trim(sha, "0123456789abcdef") == "" && CommitObjectExists(root, sha) {
				return sha
			}
		}
	}
	return ""
}

func RecentStashes(root string) []string {
	raw, err := runGit(root, "", "stash", "list", "-8", "--format=%H")
	if err != nil {
		return nil
	}
	return strings.Fields(raw)
}

package hook

import (
	"bufio"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"qoder-codecount/internal/client/config"
	"qoder-codecount/internal/client/gitutil"
	"qoder-codecount/internal/client/store"
	"qoder-codecount/internal/client/uploader"
	"qoder-codecount/pkg/attribution"
	"qoder-codecount/pkg/model"
)

func init() {
	uploader.RegisterRewriteRetrier(RetryPendingRewrites)
}

// Bind transient Git state to this commit attempt, including the ordinary
// prepare after an aborted cherry-pick. Git deletes SQUASH_MSG before post-commit.
func HandlePrepareCommitMsg(st *store.Store, workDir string) error {
	ctx, err := gitutil.ResolveRepoContext(workDir)
	if err != nil || ctx.GitDir == "" {
		return nil // Not a git repo
	}
	repoRoot, gitDir := ctx.RepoRoot, ctx.GitDir

	op, sources := "", ""
	if sha := readHeadFile(filepath.Join(gitDir, "CHERRY_PICK_HEAD")); sha != "" {
		op, sources = "cherry-pick", sha
	} else if sha := readHeadFile(filepath.Join(gitDir, "REVERT_HEAD")); sha != "" {
		op, sources = "revert", sha
	} else if f, err := os.Open(filepath.Join(gitDir, "SQUASH_MSG")); err == nil {
		defer f.Close()
		var shas []string
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if sha, ok := strings.CutPrefix(sc.Text(), "commit "); ok && (len(sha) == 40 || len(sha) == 64) {
				if _, err := hex.DecodeString(sha); err == nil {
					shas = append(shas, sha)
				}
			}
		}
		if sc.Err() == nil && len(shas) > 0 {
			op, sources = "squash", strings.Join(shas, " ")
		}
	}
	if op == "" {
		return st.ClearPendingGitOp(repoRoot)
	}
	return st.SavePendingGitOp(repoRoot, op, ctx.Head+"\n"+sources)
}

func readHeadFile(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(b))
	if len(fields) > 0 {
		return fields[0]
	}
	return ""
}

// HandleFileCheckout runs immediately after a path checkout/restore. Git
// supplies no path list, so only clear files that became completely clean.
// Never infer a restore from an editor replacing the file on disk.
func HandleFileCheckout(st *store.Store, wd string) error {
	root, err := gitutil.RepoRoot(wd)
	if err != nil {
		return err
	}
	paths, err := st.PendingSnapshotPaths(root)
	if err != nil || len(paths) == 0 {
		return err
	}
	return sweepCleanPaths(st, root, paths)
}

func sweepCleanPaths(st *store.Store, root string, paths []string) error {
	dirty, err := gitutil.DirtySpecificFiles(root, paths)
	if err != nil {
		return err
	}
	var clean, refs []string
	checkedStashes := false
	for _, p := range paths {
		if dirty[p] {
			continue
		}
		if !checkedStashes {
			refs = gitutil.RecentStashes(root)
			checkedStashes = true
		}
		if !stashedEvidence(st, root, p, refs) {
			clean = append(clean, p)
		}
	}
	return st.ConsumeAllUnconsumedForFiles(root, clean)
}

// HandlePostCommit attributes the newly created HEAD commit and enqueues it for upload.
func HandlePostCommit(st *store.Store, cfg config.Config, workDir string) error {
	repoCtx, err := gitutil.ResolveRepoContext(workDir)
	if err != nil {
		return nil
	}
	repoRoot := repoCtx.RepoRoot

	meta, err := gitutil.CommitInfo(repoRoot, "HEAD")
	if err != nil {
		return err
	}

	pending, err := st.PopPendingGitOp(repoRoot)
	if err != nil {
		return err
	}
	// Octopus merges cannot be reconstructed by Git's remerge diff.
	if len(meta.ParentSHAs) > 2 {
		st.RecordHookEvent("post-commit-skip", "merge", repoRoot, 0, "octopus "+shortCommit(meta.SHA))
		return nil
	}
	rawDiff, err := gitutil.CommitDiff(repoRoot, meta)
	if err != nil {
		return err
	}
	diffs := attribution.ParseUnifiedDiff(rawDiff)
	if len(meta.ParentSHAs) == 2 && !hasMergeAdditions(diffs) {
		return nil
	}
	patchID := gitutil.PatchIDFromDiff(repoRoot, rawDiff)
	parent := ""
	if len(meta.ParentSHAs) == 1 {
		parent = meta.ParentSHAs[0]
	}
	var inherited []string
	cherry, reason := "", ""
	if pending != nil {
		if before, src, ok := strings.Cut(pending.SourceSHA, "\n"); ok && before == parent {
			switch pending.OpType {
			case "cherry-pick":
				cherry = src
			case "squash":
				inherited = strings.Fields(src)
			case "revert":
				// A revert removes changes. Only a verified revert of a revert
				// can restore an earlier positive attribution.
				if prior := gitutil.RevertedCommit(repoRoot, src); prior != "" {
					inherited = []string{prior}
				}
			}
		}
	}
	if cherry == "" && len(inherited) == 0 && len(meta.ParentSHAs) <= 1 {
		reason, inherited = gitutil.DetectLocalRewrite(repoRoot, repoCtx.GitDir, meta.SHA, parent)
	}
	// Patch equality only corroborates an explicit Git -x source. An
	// unrelated hand-written commit may have the same stable patch ID.
	if cherry == "" && len(inherited) == 0 && len(meta.ParentSHAs) == 1 && meta.PickTrailer != "" && meta.PickTrailer != meta.SHA && patchID != "" {
		source, err := gitutil.CommitInfo(repoRoot, meta.PickTrailer)
		if err == nil && len(source.ParentSHAs) <= 1 {
			if raw, e := gitutil.CommitDiff(repoRoot, source); e == nil && gitutil.PatchIDFromDiff(repoRoot, raw) == patchID {
				cherry = source.SHA
			}
		}
	}
	var subst, all map[string]bool
	if reason == "reset-squash" {
		subst, all = extractDiffAddedFingerprints(diffs)
	}
	priors := map[string][]model.LineAttribution{}
	rw := model.RewriteReport{Reason: reason, AuthorEmail: meta.AuthorEmail, ReportedAt: time.Now()}
	sources := inherited
	if cherry != "" {
		sources = []string{cherry}
	}
	inherited = nil
	for _, sha := range sources {
		old, e := st.GetCommitRecordInRepo(repoRoot, sha)
		if e != nil {
			return e
		}
		if reason == "reset-squash" && (old == nil || !commitRetainsPriorEvidence(old, patchID, subst, all)) {
			continue
		}
		if old != nil {
			appendPrior(priors, old)
		}
		if cherry == "" {
			inherited = append(inherited, sha)
		}
		if reason != "" && !gitutil.IsCommitReachableFromAnyRef(repoRoot, sha) {
			rw.Mappings = append(rw.Mappings, model.RewriteMapping{OldSHA: sha, NewSHA: meta.SHA})
		}
	}
	var shellBatches []model.GenerationBatch
	report, consumed, err := buildCommitReport(st, cfg, repoRoot, repoCtx.Branch, gitutil.RemoteURL(repoRoot), meta, diffs, patchID, priors, cherry, inherited, &shellBatches)
	if err != nil {
		return err
	}
	if previous, e := st.GetCommitRecordInRepo(repoRoot, meta.SHA); e != nil {
		return e
	} else if previous != nil {
		mergeRecordedLines(&report, previous)
	}
	rw.RepoName = report.RepoName
	if err := st.Publish(repoRoot, []model.CommitReport{report}, consumed, rw, nil, shellBatches); err != nil {
		return err
	}
	sweepCleanCommittedFiles(st, repoRoot, report.Files)
	st.RecordHookEvent("post-commit", report.RepoName, repoRoot, report.AIPureLines+report.AIModifiedLines,
		"total="+strconv.Itoa(report.TotalAdded)+" sha="+shortCommit(meta.SHA))

	// Orphaned commit detection (`git reset --hard`, `git pull -f`) runs asynchronously
	// inside the detached background `flush` process so `git commit` returns immediately.
	uploader.SpawnBackgroundFlush(cfg)
	return nil
}

// HandlePostRewrite processes Git's post-rewrite hook (triggered automatically on `commit --amend` and `rebase`).
// Stdin lines have format: `<old-sha> <new-sha> [extra-info]`.
func HandlePostRewrite(st *store.Store, cfg config.Config, workDir, reason string, r io.Reader) error {
	repoRoot, err := gitutil.RepoRoot(workDir)
	if err != nil {
		return nil
	}

	var mappings []model.RewriteMapping
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		oldSHA, newSHA := fields[0], fields[1]
		mappings = append(mappings, model.RewriteMapping{OldSHA: oldSHA, NewSHA: newSHA})
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if len(mappings) == 0 {
		return nil
	}

	// If `HandlePostCommit` already processed this exact `commit --amend` via reflog 5ms earlier,
	// skip duplicate processing so we don't enqueue a second payload or spawn a racing flush process.
	if reason == "amend" && len(mappings) == 1 {
		if existing, _ := st.GetCommitRecordInRepo(repoRoot, mappings[0].NewSHA); existing != nil {
			for _, rf := range existing.RewrittenFrom {
				if rf == mappings[0].OldSHA {
					return nil
				}
			}
		}
	}

	if err := processRewriteMappings(st, cfg, repoRoot, reason, mappings, true); err != nil {
		return err
	}
	uploader.SpawnBackgroundFlush(cfg)
	return nil
}

// RetryPendingRewrites re-attempts any previously failed post-rewrite mappings before orphan GC runs (#8).
func RetryPendingRewrites(st *store.Store, cfg config.Config) {
	batches, err := st.ListPendingRewrites()
	if err != nil || len(batches) == 0 {
		return
	}
	for _, b := range batches {
		if info, err := os.Stat(filepath.FromSlash(b.RepoRoot)); err != nil || !info.IsDir() {
			continue
		}
		_ = processRewriteMappings(st, cfg, b.RepoRoot, b.Reason, b.Mappings, false)
	}
}

func processRewriteMappings(st *store.Store, cfg config.Config, repoRoot, reason string, mappings []model.RewriteMapping, persistFailures bool) error {
	newToOlds := make(map[string][]string)
	var orderedNewSHAs []string
	for _, m := range mappings {
		if m.OldSHA == "" || m.NewSHA == "" {
			continue
		}
		if _, exists := newToOlds[m.NewSHA]; !exists {
			orderedNewSHAs = append(orderedNewSHAs, m.NewSHA)
		}
		newToOlds[m.NewSHA] = append(newToOlds[m.NewSHA], m.OldSHA)
	}
	if len(orderedNewSHAs) == 0 {
		return nil
	}

	remoteURL := gitutil.RemoteURL(repoRoot)
	repoName := gitutil.NormalizeRepoName(remoteURL, repoRoot)
	if persistFailures {
		if err := st.SavePendingRewrites(repoRoot, reason, mappings); err != nil {
			return err
		}
	}
	branch, email := gitutil.CurrentBranch(repoRoot), gitutil.UserEmail(repoRoot)
	for _, newSHA := range orderedNewSHAs {
		oldSHAs := newToOlds[newSHA]
		// Merge prior line attributions from all oldSHAs (handles squash where N old -> 1 new)
		priorByFile := make(map[string][]model.LineAttribution)
		for _, oldSHA := range oldSHAs {
			oldRec, e := st.GetCommitRecordInRepo(repoRoot, oldSHA)
			if e != nil {
				return e
			}
			if oldRec != nil {
				appendPrior(priorByFile, oldRec)
			}
		}
		meta, err := gitutil.CommitInfo(repoRoot, newSHA)
		if err != nil {
			continue
		}
		rawDiff, err := gitutil.CommitDiff(repoRoot, meta)
		if err != nil {
			continue
		}
		diffs := attribution.ParseUnifiedDiff(rawDiff)
		if len(meta.ParentSHAs) > 1 && !hasMergeAdditions(diffs) {
			var resolved []model.RewriteMapping
			for _, old := range oldSHAs {
				resolved = append(resolved, model.RewriteMapping{OldSHA: old, NewSHA: newSHA})
			}
			if err := st.Publish(repoRoot, nil, nil, model.RewriteReport{}, resolved, nil); err != nil {
				return err
			}
			continue
		}
		patchID := gitutil.PatchIDFromDiff(repoRoot, rawDiff)
		report, consumedIDs, err := buildCommitReport(st, cfg, repoRoot, branch, remoteURL, meta, diffs, patchID, priorByFile, "", oldSHAs, nil)
		if err != nil {
			continue
		}

		// post-commit may already have consumed evidence for this exact SHA
		// (e.g. a conflict resolution during rebase). Combine by position, not time.
		if fresh, _ := st.GetCommitRecordInRepo(repoRoot, newSHA); fresh != nil {
			mergeRecordedLines(&report, fresh)
		}
		rw := model.RewriteReport{Reason: reason, RepoName: repoName, AuthorEmail: email, ReportedAt: time.Now()}
		var resolved []model.RewriteMapping
		for _, old := range oldSHAs {
			m := model.RewriteMapping{OldSHA: old, NewSHA: newSHA}
			resolved = append(resolved, m)
			if old != newSHA && !gitutil.IsCommitReachableFromAnyRef(repoRoot, old) {
				rw.Mappings = append(rw.Mappings, m)
			}
		}
		if err := st.Publish(repoRoot, []model.CommitReport{report}, consumedIDs, rw, resolved, nil); err != nil {
			return err
		}
	}

	return nil
}

func appendPrior(dst map[string][]model.LineAttribution, rec *model.CommitReport) {
	for _, l := range rec.Lines {
		dst[l.FilePath] = append(dst[l.FilePath], l)
	}
}

func extractDiffAddedFingerprints(diffs []attribution.FileDiff) (subst map[string]bool, all map[string]bool) {
	subst = make(map[string]bool)
	all = make(map[string]bool)
	for _, fd := range diffs {
		for _, al := range fd.AddedLines {
			norm := attribution.NormalizeLine(al.Content)
			if norm == "" {
				continue
			}
			fp := fd.FilePath + "\x00" + attribution.Fingerprint(norm)
			all[fp] = true
			if fd.OldFilePath != "" {
				prev := fd.OldFilePath + "\x00" + attribution.Fingerprint(norm)
				all[prev] = true
				if !attribution.IsTrivialLine(norm) {
					subst[prev] = true
				}
			}
			if !attribution.IsTrivialLine(norm) {
				subst[fp] = true
			}
		}
	}
	return subst, all
}

func commitRetainsPriorEvidence(oldRec *model.CommitReport, newPatchID string, addedSubstFPs, addedAllFPs map[string]bool) bool {
	if newPatchID != "" && oldRec.PatchID != "" && newPatchID == oldRec.PatchID {
		return true
	}
	substAI := 0
	totalAI := 0
	for _, l := range oldRec.Lines {
		isAI := l.Category == model.CategoryAIPure || l.Category == model.CategoryAIModified
		fp := l.Fingerprint
		if fp == "" && l.Normalized != "" {
			fp = attribution.Fingerprint(l.Normalized)
		}
		if fp == "" {
			continue
		}
		subst := l.Normalized == "" || !attribution.IsTrivialLine(l.Normalized)
		if isAI {
			totalAI++
			if subst {
				substAI++
				if addedSubstFPs[l.FilePath+"\x00"+fp] {
					return true
				}
			}
		}
	}
	if substAI > 0 {
		return false
	}
	if totalAI > 0 {
		for _, l := range oldRec.Lines {
			if l.Category == model.CategoryAIPure || l.Category == model.CategoryAIModified {
				if addedAllFPs[l.FilePath+"\x00"+l.Fingerprint] {
					return true
				}
			}
		}
		return false
	}
	for _, l := range oldRec.Lines {
		if addedSubstFPs[l.FilePath+"\x00"+l.Fingerprint] {
			return true
		}
	}
	return false
}

func buildCommitReport(
	st *store.Store,
	cfg config.Config,
	repoRoot string,
	branch, remoteURL string,
	meta gitutil.CommitMeta,
	fileDiffs []attribution.FileDiff,
	patchID string,
	priorByFile map[string][]model.LineAttribution,
	cherryPickFrom string,
	rewrittenFrom []string,
	shellBatches *[]model.GenerationBatch,
) (model.CommitReport, []int64, error) {

	opts := attribution.Options{
		SimilarityThreshold: cfg.SimilarityThreshold,
		IgnoreBlankLines:    cfg.IgnoreBlankLines,
		MaxLineDistance:     60,
	}

	hookEventsSeen := st.CountAIHookEvents()
	report := model.CommitReport{
		CommitSHA:      meta.SHA,
		ParentSHAs:     meta.ParentSHAs,
		PatchID:        patchID,
		RepoURL:        remoteURL,
		RepoName:       gitutil.NormalizeRepoName(remoteURL, repoRoot),
		Branch:         branch,
		AuthorName:     meta.AuthorName,
		AuthorEmail:    meta.AuthorEmail,
		EmployeeID:     cfg.EmployeeID,
		CommitMessage:  meta.Subject,
		CommittedAt:    meta.CommittedAt,
		ClientVersion:  config.ClientVersion,
		ClientOS:       runtime.GOOS + "/" + runtime.GOARCH,
		HookEventsSeen: &hookEventsSeen,
		CherryPickFrom: cherryPickFrom,
		RewrittenFrom:  rewrittenFrom,
		Status:         model.StatusActive,
	}

	var shell store.ShellCommit
	var shellBase worktreeBaseline
	history := historyLookup{st: st, root: repoRoot, until: time.Now().Add(1500 * time.Millisecond), cache: map[string]map[int]model.LineAttribution{}}
	if len(rewrittenFrom) == 0 && cherryPickFrom == "" {
		parent := ""
		if len(meta.ParentSHAs) == 1 {
			parent = meta.ParentSHAs[0]
		}
		if pending, ok := st.PendingShellCommit(repoRoot, parent); ok {
			if raw, found, err := st.PreToolContent(repoRoot, pending.Key, ""); err == nil && found {
				if b, valid := decodeBaseline(raw); valid && b.Head == parent && b.Staged != nil {
					shell, shellBase = pending, b
				}
			}
		}
		if cfg.EnableCrossCommitBlame && parent != "" {
			if sinceTS := st.EarliestLocalAICommitTime(repoRoot); sinceTS > 0 {
				history.parent = parent
				history.sinceTS = sinceTS
			}
		}
	}
	var allConsumedIDs []int64
	stashes := sync.OnceValue(func() []string { return gitutil.RecentStashes(repoRoot) })
	for _, fd := range fileDiffs {
		if fd.FilePath == "" {
			continue
		}
		var snaps []model.AISnapshotLine
		var loadErr error
		loadSnaps := func(p string) {
			if p == "" {
				return
			}
			s, e := st.GetAISnapshots(repoRoot, p)
			if e != nil {
				loadErr = e
				return
			}
			snaps = append(snaps, activeEvidence(repoRoot, branch, meta, fd, s, stashes)...)
		}
		if shellBatches != nil { // Historical post-rewrite replay must not consume the current worktree.
			loadSnaps(fd.FilePath)
			// If the file was renamed (`git mv old new` + edit), also match AI snapshots recorded under OldFilePath
			if fd.OldFilePath != "" && fd.OldFilePath != fd.FilePath {
				loadSnaps(fd.OldFilePath)
			}
		}

		if loadErr != nil {
			return report, nil, loadErr
		}
		if shell.Key != "" && shellBatches != nil {
			generated := shellCommitSnapshots(st, shell, shellBase, meta.SHA, fd)
			if batch := generationBatch(cfg, repoRoot, branch, generated); batch != nil {
				*shellBatches = append(*shellBatches, *batch)
			}
			snaps = append(snaps, generated...)
		}
		var priors []model.LineAttribution
		if priorByFile != nil {
			priors = append(priors, priorByFile[fd.FilePath]...)
			if fd.OldFilePath != "" && fd.OldFilePath != fd.FilePath {
				priors = append(priors, priorByFile[fd.OldFilePath]...)
			}
		}

		stat, attrs, consumed := attribution.ReclassifyWithPriorConsumed(fd, priors, snaps, opts)
		history.inherit(fd, opts, &stat, attrs)
		allConsumedIDs = append(allConsumedIDs, consumed...)
		report.Files = append(report.Files, stat)
		report.Lines = append(report.Lines, attrs...)
	}
	report.RecalculateTotals()
	return report, allConsumedIDs, nil
}

func mergeRecordedLines(report, fresh *model.CommitReport) {
	type pos struct {
		path string
		line int
	}
	byPos := make(map[pos]model.LineAttribution)
	for _, l := range fresh.Lines {
		if l.Category != model.CategoryHumanPure {
			byPos[pos{l.FilePath, l.LineNumber}] = l
		}
	}
	if len(byPos) == 0 {
		return
	}
	for i, l := range report.Lines {
		if prev, ok := byPos[pos{l.FilePath, l.LineNumber}]; ok && prev.Fingerprint == l.Fingerprint && l.Category == model.CategoryHumanPure {
			report.Lines[i] = prev
		}
	}
	lines := groupLinesByFile(report.Lines)
	for i, f := range report.Files {
		attribution.Recount(&report.Files[i], lines[f.FilePath])
	}
	report.RecalculateTotals()
}

func groupLinesByFile(lines []model.LineAttribution) map[string][]model.LineAttribution {
	m := make(map[string][]model.LineAttribution)
	for _, l := range lines {
		m[l.FilePath] = append(m[l.FilePath], l)
	}
	return m
}

func sweepCleanCommittedFiles(st *store.Store, repoRoot string, committedFiles []model.FileStat) {
	if len(committedFiles) == 0 {
		return
	}
	var candidatePaths []string
	for _, f := range committedFiles {
		if f.OldFilePath != "" && f.OldFilePath != f.FilePath {
			candidatePaths = append(candidatePaths, f.OldFilePath)
		}
		if f.FilePath != "" {
			candidatePaths = append(candidatePaths, f.FilePath)
		}
	}
	// Fast path (99% of commits): if SQLite has no remaining unconsumed/undo snapshots
	// for any of the committed files, skip spawning `git status` completely (0ms).
	pendingPaths := st.FilesWithPendingSnapshots(repoRoot, candidatePaths)
	if len(pendingPaths) == 0 {
		return
	}
	_ = sweepCleanPaths(st, repoRoot, pendingPaths)
}

func hasMergeAdditions(diffs []attribution.FileDiff) bool {
	for _, fd := range diffs {
		for _, line := range fd.AddedLines {
			if strings.TrimSpace(line.Content) != "" {
				return true
			}
		}
	}
	return false
}

func shortCommit(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

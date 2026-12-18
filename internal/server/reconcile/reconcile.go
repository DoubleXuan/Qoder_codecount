package reconcile

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"qoder-codecount/internal/server/store"
	"qoder-codecount/pkg/attribution"
	"qoder-codecount/pkg/model"
)

// IngestCommit stores a client-reported commit and runs server-side attribution inheritance
// for cross-machine cherry-picks (when the cherry-picking machine lacked local AI snapshots).
func IngestCommit(st *store.Store, report model.CommitReport) (model.CommitReport, error) {
	if report.Status == "" {
		report.Status = model.StatusActive
	}

	// Guard against out-of-order duplicate packets for the exact same immutable Git commit SHA
	// within the same repository: if already reconciled with non-zero AI attribution, never clobber it
	// with a stale 0-AI packet.
	if report.AIPureLines == 0 && report.AIModifiedLines == 0 {
		if existing, err := st.GetCommitInRepo(report.RepoName, report.CommitSHA); err == nil && existing != nil &&
			(existing.AIPureLines > 0 || existing.AIModifiedLines > 0) {
			return *existing, reconcileDependents(st, report.RepoName, []string{report.CommitSHA})
		}
	}

	var err error
	report, err = inheritSources(st, report)
	if err != nil {
		return report, err
	}
	if err := st.UpsertCommit(report); err != nil {
		return report, err
	}
	return report, reconcileDependents(st, report.RepoName, []string{report.CommitSHA})
}

func inheritSources(st *store.Store, report model.CommitReport) (model.CommitReport, error) {
	// Patch equality is not provenance. A verified client operation supplies
	// the source SHA(s), also when a backup ref keeps a reset source alive.
	if report.TotalAdded > 0 && (report.CherryPickFrom != "" || len(report.RewrittenFrom) > 0) {
		sources := report.RewrittenFrom
		note := "inherited_rewrite"
		if report.CherryPickFrom != "" {
			sources = []string{report.CherryPickFrom}
			note = "inherited_cherry_pick:" + shortSHA(report.CherryPickFrom)
		}
		var prior model.CommitReport
		for _, sha := range sources {
			if sha == report.CommitSHA {
				continue
			}
			old, err := st.GetCommitInRepo(report.RepoName, sha)
			if err != nil {
				return report, err
			}
			if old != nil && (old.AIPureLines+old.AIModifiedLines) > 0 && !strings.HasPrefix(old.ReconcileNote, "manual") {
				if len(sources) == 1 {
					prior = *old
				} else {
					prior.Lines = append(prior.Lines, old.Lines...)
				}
			}
		}
		if len(prior.Lines) > 0 || prior.TotalAdded > 0 {
			report = inheritAttribution(report, &prior, note)
		}
	}

	return report, nil
}

// Offline clients can upload a chain of picks and rewrites in reverse order.
// Follow only explicit, repository-scoped links. Visit cycles at most once.
func reconcileDependents(st *store.Store, repo string, arrived []string) error {
	if repo == "" {
		return nil
	}
	seen := make(map[string]bool)
	for i := 0; i < len(arrived); i++ {
		sha := arrived[i]
		if seen[sha] {
			continue
		}
		seen[sha] = true
		targets, err := st.AttributionTargets(repo, sha)
		if err != nil {
			return err
		}
		for _, target := range targets {
			if seen[target] {
				continue
			}
			c, err := st.GetCommitInRepo(repo, target)
			if err != nil {
				return err
			}
			if c == nil || strings.HasPrefix(c.ReconcileNote, "manual") || strings.HasPrefix(c.ReconcileNote, "gitlab_mr_squash") {
				continue
			}
			updated, err := inheritSources(st, *c)
			if err != nil {
				return err
			}
			if updated.AIPureLines+updated.AIModifiedLines > c.AIPureLines+c.AIModifiedLines {
				if err := st.UpsertCommit(updated); err != nil {
					return err
				}
			}
			if updated.AIPureLines+updated.AIModifiedLines > 0 {
				arrived = append(arrived, target)
			}
		}
	}
	reconcileLateSquashTargets(st, repo, arrived)
	return nil
}

// IngestRewrite handles post-rewrite events (commit --amend, git rebase, squash).
// It marks superseded old SHAs so they are never double-counted, and reconciles new SHAs.
func IngestRewrite(st *store.Store, rw model.RewriteReport) error {
	newToOlds := make(map[string][]string)
	for _, m := range rw.Mappings {
		if m.OldSHA != "" && m.NewSHA != "" && m.OldSHA != m.NewSHA {
			newToOlds[m.NewSHA] = append(newToOlds[m.NewSHA], m.OldSHA)
		}
	}

	// Prepare attribution before applying the entire rewrite in one transaction.
	for i, nc := range rw.NewCommits {
		if nc.RepoName == "" {
			nc.RepoName = rw.RepoName
		}
		if len(nc.RewrittenFrom) == 0 {
			nc.RewrittenFrom = newToOlds[nc.CommitSHA]
		}
		var err error
		nc, err = inheritSources(st, nc)
		if err != nil {
			return err
		}
		rw.NewCommits[i] = nc
	}
	if err := st.ApplyRewrite(rw); err != nil {
		return err
	}
	var newSHAs []string
	for _, nc := range rw.NewCommits {
		if nc.CommitSHA != "" {
			newSHAs = append(newSHAs, nc.CommitSHA)
		}
	}
	return reconcileDependents(st, rw.RepoName, newSHAs)
}

func IsDefaultBranch(branch, defaultBranch string) bool {
	if defaultBranch != "" {
		return branch == defaultBranch
	}
	return branch == "main" || branch == "master"
}

// ReconcileGitLabPush marks commits pushed to the default branch as merged_to_main.
func ReconcileGitLabPush(st *store.Store, repoName, ref, defaultBranch string, commitSHAs []string) error {
	if err := st.RecordGitLabEvent("push", repoName, ref, fmt.Sprintf("%d commits", len(commitSHAs))); err != nil {
		return err
	}
	if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok && IsDefaultBranch(branch, defaultBranch) {
		return st.MarkMergedToMain(repoName, commitSHAs)
	}
	return nil
}

// ReconcileGitLabMRMerge reconciles only confirmed squashes. Ordinary merges
// preserve their source commits and must never be passed to this function.
func ReconcileGitLabMRMerge(
	st *store.Store,
	repoName, targetBranch, mergeCommitSHA, authorName, authorEmail, title string,
	sourceCommitSHAs []string,
	squashDiffs []attribution.FileDiff,
) error {
	if mergeCommitSHA == "" {
		return fmt.Errorf("missing squash commit SHA")
	}
	rw := model.RewriteReport{Reason: "gitlab_mr_squash", RepoName: repoName}
	var knownSources []*model.CommitReport
	seen := make(map[string]bool)
	for _, sha := range sourceCommitSHAs {
		if sha == "" || sha == mergeCommitSHA || seen[sha] {
			continue
		}
		seen[sha] = true
		c, err := st.GetCommitInRepo(repoName, sha)
		if err != nil {
			return err
		}
		if c != nil && c.RepoName != "" && c.RepoName != repoName {
			continue
		}
		rw.Mappings = append(rw.Mappings, model.RewriteMapping{OldSHA: sha, NewSHA: mergeCommitSHA})
		if c != nil && isUsableSquashSource(c, mergeCommitSHA) {
			knownSources = append(knownSources, c)
		}
	}
	// Sort knownSources deterministically so commit-level metadata and tie-breaking are 100% independent
	// of which employee's client uploaded first (#5).
	sort.SliceStable(knownSources, func(i, j int) bool {
		if knownSources[i].AuthorEmail != knownSources[j].AuthorEmail {
			if knownSources[i].AuthorEmail == "" {
				return false
			}
			if knownSources[j].AuthorEmail == "" {
				return true
			}
			return knownSources[i].AuthorEmail < knownSources[j].AuthorEmail
		}
		return knownSources[i].CommitSHA < knownSources[j].CommitSHA
	})

	existing, err := st.GetCommitInRepo(repoName, mergeCommitSHA)
	if err != nil {
		return err
	}
	if existing != nil {
		// Never revive or overwrite a manually rolled-back / non-squash commit.
		if existing.Status == model.StatusSuperseded || !strings.HasPrefix(existing.ReconcileNote, "gitlab_mr_squash") {
			return st.ApplyRewrite(rw)
		}
		// Never downgrade an authoritative diff-backed squash back to a source-sum estimate (#6):
		// if no new diff was supplied on this invocation, reconstruct the stored diff (including empty/deleted-only diffs).
		if squashDiffs == nil && strings.HasPrefix(existing.ReconcileNote, "gitlab_mr_squash_diff:") {
			squashDiffs = fileDiffsFromStoredLines(existing.Lines, existing.Files)
		}
		if len(knownSources) == 0 && squashDiffs == nil {
			return st.ApplyRewrite(rw)
		}
	}
	if squashDiffs == nil && (len(knownSources) == 0 || len(knownSources) < len(rw.Mappings)) {
		// A partial estimate must not retire source reports still in flight.
		// Keep the per-source estimates until a complete webhook can replace them.
		return nil
	}
	save := func(report model.CommitReport) error {
		rw.NewCommits = []model.CommitReport{report}
		return st.ApplyRewrite(rw)
	}

	squashed := model.CommitReport{
		CommitSHA:     mergeCommitSHA,
		RepoName:      repoName,
		Branch:        targetBranch,
		AuthorName:    authorName,
		AuthorEmail:   authorEmail,
		CommitMessage: title,
		CommittedAt:   time.Now().UTC(),
		Status:        model.StatusActive,
		// Main-branch membership is recorded independently by the webhook.
		ReconcileNote: fmt.Sprintf("gitlab_mr_squash:%d_commits", len(knownSources)),
	}

	type lineAuthor struct {
		name, email, empID string
	}
	type fileFP struct {
		file, fp string
	}
	humanAuthorByFileFP := make(map[fileFP]lineAuthor)
	priorByFile := make(map[string][]model.LineAttribution)
	for _, src := range knownSources {
		squashed.RewrittenFrom = append(squashed.RewrittenFrom, src.CommitSHA)
		if squashed.AuthorEmail == "" && src.AuthorEmail != "" {
			squashed.AuthorEmail = src.AuthorEmail
			squashed.AuthorName = src.AuthorName
			squashed.EmployeeID = src.EmployeeID
		}
		for _, l := range src.Lines {
			if l.AuthorEmail == "" {
				l.AuthorName = src.AuthorName
				l.AuthorEmail = src.AuthorEmail
				l.EmployeeID = src.EmployeeID
			}
			if l.Fingerprint != "" && l.AuthorEmail != "" {
				k := fileFP{l.FilePath, l.Fingerprint}
				if _, exists := humanAuthorByFileFP[k]; !exists {
					humanAuthorByFileFP[k] = lineAuthor{l.AuthorName, l.AuthorEmail, l.EmployeeID}
				}
			}
			priorByFile[l.FilePath] = append(priorByFile[l.FilePath], l)
		}
	}

	if existing != nil {
		squashed.MergedToMain = squashed.MergedToMain || existing.MergedToMain
		if squashed.CommitMessage == "" {
			squashed.CommitMessage = existing.CommitMessage
		}
		if existing.AuthorEmail != "" && squashed.AuthorEmail == "" {
			squashed.AuthorEmail = existing.AuthorEmail
			squashed.AuthorName = existing.AuthorName
			squashed.EmployeeID = existing.EmployeeID
		}
	}

	// Exact path: if actual final commit diff was retrieved from GitLab API, reclassify final diff lines!
	// A successful empty diff means no lines survived; nil means no API was configured.
	if squashDiffs != nil {
		opts := attribution.DefaultOptions()
		for _, fd := range squashDiffs {
			if fd.FilePath == "" {
				continue
			}
			priors := priorByFile[fd.FilePath]
			if fd.OldFilePath != "" && fd.OldFilePath != fd.FilePath {
				priors = append(priors, priorByFile[fd.OldFilePath]...)
			}
			stat, attrs := attribution.ReclassifyWithPrior(fd, priors, nil, opts)
			for i := range attrs {
				if attrs[i].AuthorEmail == "" {
					if la, ok := humanAuthorByFileFP[fileFP{fd.FilePath, attrs[i].Fingerprint}]; ok {
						attrs[i].AuthorName, attrs[i].AuthorEmail, attrs[i].EmployeeID = la.name, la.email, la.empID
					} else if fd.OldFilePath != "" {
						if la, ok := humanAuthorByFileFP[fileFP{fd.OldFilePath, attrs[i].Fingerprint}]; ok {
							attrs[i].AuthorName, attrs[i].AuthorEmail, attrs[i].EmployeeID = la.name, la.email, la.empID
						}
					}
					if attrs[i].AuthorEmail == "" {
						attrs[i].AuthorName, attrs[i].AuthorEmail, attrs[i].EmployeeID = squashed.AuthorName, squashed.AuthorEmail, squashed.EmployeeID
					}
				}
			}
			squashed.Files = append(squashed.Files, stat)
			squashed.Lines = append(squashed.Lines, attrs...)
		}
		squashed.ReconcileNote = fmt.Sprintf("gitlab_mr_squash_diff:%d_commits", len(knownSources))
		squashed.RecalculateTotals()
		return save(squashed)
	}

	// Fallback path when GitLab API token is not configured: aggregate source commit file stats
	// while preserving per-line original authorship (#5).
	fileMap := make(map[string]*model.FileStat)
	for _, src := range knownSources {
		files := src.Files
		if len(files) == 0 {
			// Some legacy clients sent only totals. Keep their contribution
			// even when other sources have complete per-file reports.
			files = []model.FileStat{{FilePath: "_summary_", Language: "Unknown",
				TotalAdded: src.TotalAdded, TotalDeleted: src.TotalDeleted,
				AIPureLines: src.AIPureLines, AIModifiedLines: src.AIModifiedLines, HumanPureLines: src.HumanPureLines,
				AgentPureLines: src.AgentPureLines, AgentModifiedLines: src.AgentModifiedLines,
				CompletionPureLines: src.CompletionPureLines, CompletionModLines: src.CompletionModLines}}
		}
		if len(src.Lines) > 0 {
			for _, l := range src.Lines {
				if l.AuthorEmail == "" {
					l.AuthorName, l.AuthorEmail, l.EmployeeID = src.AuthorName, src.AuthorEmail, src.EmployeeID
				}
				squashed.Lines = append(squashed.Lines, l)
			}
		} else if src.TotalAdded > 0 {
			for _, f := range files {
				squashed.Lines = append(squashed.Lines, synthesizeAuthorLines(src, f)...)
			}
		}
		for _, f := range files {
			agg, ok := fileMap[f.FilePath]
			if !ok {
				cp := f
				fileMap[f.FilePath] = &cp
			} else {
				agg.TotalAdded += f.TotalAdded
				agg.TotalDeleted += f.TotalDeleted
				agg.AIPureLines += f.AIPureLines
				agg.AIModifiedLines += f.AIModifiedLines
				agg.HumanPureLines += f.HumanPureLines
				agg.AgentPureLines += f.AgentPureLines
				agg.AgentModifiedLines += f.AgentModifiedLines
				agg.CompletionPureLines += f.CompletionPureLines
				agg.CompletionModLines += f.CompletionModLines
			}
		}
	}

	for _, f := range fileMap {
		squashed.Files = append(squashed.Files, *f)
	}
	squashed.RecalculateTotals()

	return save(squashed)
}

// inheritAttribution re-evaluates target's lines against src's prior line attributions.
func inheritAttribution(target model.CommitReport, src *model.CommitReport, reason string) model.CommitReport {
	if len(target.Lines) == 0 || len(src.Lines) == 0 {
		// Direct copy fallback when line-level details weren't attached
		if target.TotalAdded == src.TotalAdded && target.TotalAdded > 0 && target.PatchID != "" && target.PatchID == src.PatchID && target.AIPureLines+target.AIModifiedLines == 0 {
			target.AIPureLines = src.AIPureLines
			target.AIModifiedLines = src.AIModifiedLines
			target.HumanPureLines = src.HumanPureLines
			target.AgentPureLines = src.AgentPureLines
			target.AgentModifiedLines = src.AgentModifiedLines
			target.CompletionPureLines = src.CompletionPureLines
			target.CompletionModLines = src.CompletionModLines
			target.ReconcileNote = reason
		}
		return target
	}

	priorByFile := make(map[string][]model.LineAttribution)
	for _, l := range src.Lines {
		priorByFile[l.FilePath] = append(priorByFile[l.FilePath], l)
	}

	// Keep stronger evidence gathered on the target, including conflict edits.
	current := make(map[string]map[int]model.LineAttribution)
	for _, l := range target.Lines {
		if l.Normalized == "" && l.Fingerprint != "" {
			return target
		}
		if current[l.FilePath] == nil {
			current[l.FilePath] = map[int]model.LineAttribution{}
		}
		current[l.FilePath][l.LineNumber] = l
	}
	var newFiles []model.FileStat
	var newLines []model.LineAttribution
	for _, fd := range fileDiffsFromStoredLines(target.Lines, target.Files) {
		priors := priorByFile[fd.FilePath]
		if fd.OldFilePath != "" && fd.OldFilePath != fd.FilePath {
			priors = append(priors, priorByFile[fd.OldFilePath]...)
		}
		stat, attrs := attribution.ReclassifyWithPrior(fd, priors, nil, attribution.DefaultOptions())
		for i, a := range attrs {
			old := current[fd.FilePath][a.LineNumber]
			if old.Category != model.CategoryHumanPure || a.Category == model.CategoryHumanPure {
				attrs[i] = old
			}
		}
		attribution.Recount(&stat, attrs)
		newFiles = append(newFiles, stat)
		newLines = append(newLines, attrs...)
	}
	target.Files = newFiles
	target.Lines = newLines
	target.RecalculateTotals()
	target.ReconcileNote = reason
	return target
}

func isUsableSquashSource(c *model.CommitReport, squashSHA string) bool {
	if c == nil {
		return false
	}
	if c.Status == model.StatusActive {
		return true
	}
	if strings.HasPrefix(c.ReconcileNote, "manual") || c.ReconcileNote == "abandoned_local" {
		return false
	}
	expectedPrefix := fmt.Sprintf("superseded_by_gitlab_mr:%.8s", squashSHA)
	return c.ReconcileNote == expectedPrefix
}

func synthesizeAuthorLines(src *model.CommitReport, file model.FileStat) []model.LineAttribution {
	var out []model.LineAttribution
	lineNo := 1
	emit := func(n int, cat model.AttributionCategory, source model.SourceType) {
		for i := 0; i < n; i++ {
			out = append(out, model.LineAttribution{
				FilePath:    file.FilePath,
				LineNumber:  lineNo,
				Fingerprint: fmt.Sprintf("%s:%d", src.CommitSHA, lineNo),
				Category:    cat,
				Source:      source,
				AuthorName:  src.AuthorName,
				AuthorEmail: src.AuthorEmail,
				EmployeeID:  src.EmployeeID,
			})
			lineNo++
		}
	}
	agPure := file.AgentPureLines
	coPure := file.CompletionPureLines
	if agPure+coPure < file.AIPureLines {
		agPure += file.AIPureLines - (agPure + coPure)
	}
	agMod := file.AgentModifiedLines
	coMod := file.CompletionModLines
	if agMod+coMod < file.AIModifiedLines {
		agMod += file.AIModifiedLines - (agMod + coMod)
	}
	hu := file.HumanPureLines
	if agPure+coPure+agMod+coMod+hu < file.TotalAdded {
		hu += file.TotalAdded - (agPure + coPure + agMod + coMod + hu)
	}
	emit(agPure, model.CategoryAIPure, model.SourceAgent)
	emit(coPure, model.CategoryAIPure, model.SourceCompletion)
	emit(agMod, model.CategoryAIModified, model.SourceAgent)
	emit(coMod, model.CategoryAIModified, model.SourceCompletion)
	emit(hu, model.CategoryHumanPure, model.SourceHuman)
	return out
}

func fileDiffsFromStoredLines(lines []model.LineAttribution, files []model.FileStat) []attribution.FileDiff {
	oldPaths := map[string]string{}
	deletedByFile := make(map[string]int, len(files))
	for _, f := range files {
		deletedByFile[f.FilePath] = f.TotalDeleted
		oldPaths[f.FilePath] = f.OldFilePath
	}
	byFile := make(map[string][]attribution.AddedLine)
	seenFile := make(map[string]bool)
	var order []string
	for _, l := range lines {
		if !seenFile[l.FilePath] {
			seenFile[l.FilePath] = true
			order = append(order, l.FilePath)
		}
		byFile[l.FilePath] = append(byFile[l.FilePath], attribution.AddedLine{
			LineNumber: l.LineNumber,
			Content:    l.Normalized,
		})
	}
	// Preserve deleted-only files (`TotalAdded == 0, TotalDeleted > 0`) that have no rows in `commit_lines` (#6)!
	for _, f := range files {
		if f.FilePath != "" && !seenFile[f.FilePath] {
			seenFile[f.FilePath] = true
			order = append(order, f.FilePath)
		}
	}
	out := make([]attribution.FileDiff, 0, len(order))
	for _, fp := range order {
		out = append(out, attribution.FileDiff{
			FilePath: fp, OldFilePath: oldPaths[fp],
			AddedLines:   byFile[fp],
			DeletedCount: deletedByFile[fp],
		})
	}
	return out
}

func reconcileLateSquashTargets(st *store.Store, repoName string, arrivedSourceSHAs []string) {
	seenSquash := make(map[string]bool)
	for _, srcSHA := range arrivedSourceSHAs {
		targets, err := st.FindSquashTargetsForSource(repoName, srcSHA)
		if err != nil {
			continue
		}
		for _, squashSHA := range targets {
			if seenSquash[squashSHA] {
				continue
			}
			seenSquash[squashSHA] = true
			existing, err := st.GetCommitInRepo(repoName, squashSHA)

			if err != nil || existing == nil || !strings.HasPrefix(existing.ReconcileNote, "gitlab_mr_squash") {
				continue
			}
			srcSHAs, err := st.ListSquashSources(existing.RepoName, squashSHA)
			if err != nil || len(srcSHAs) == 0 {
				continue
			}
			var diffs []attribution.FileDiff
			if strings.HasPrefix(existing.ReconcileNote, "gitlab_mr_squash_diff:") {
				diffs = fileDiffsFromStoredLines(existing.Lines, existing.Files)
			}
			// Pass empty authorName/authorEmail so primary header author is recomputed deterministically
			// across all known source commits rather than sticking to whichever source arrived first (#5).
			_ = ReconcileGitLabMRMerge(st, existing.RepoName, existing.Branch, squashSHA,
				"", "", existing.CommitMessage, srcSHAs, diffs)
		}
	}
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

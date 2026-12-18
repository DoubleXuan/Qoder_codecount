package attribution

import (
	"math"

	"qoder-codecount/pkg/model"
)

// Options configures the two-stage attribution classifier.
type Options struct {
	SimilarityThreshold float64 // Minimum similarity to classify an edited AI line as ai_modified (default 0.50)
	IgnoreBlankLines    bool    // Skip blank/whitespace-only lines when counting (default true)
	MaxLineDistance     int     // Hard proximity window for Stage-2 fuzzy matching on working-tree snapshots (default 60)
}

// DefaultOptions returns recommended enterprise defaults.
func DefaultOptions() Options {
	return Options{
		SimilarityThreshold: 0.50,
		IgnoreBlankLines:    true,
		MaxLineDistance:     60,
	}
}

// ClassifyFile classifies every added line in a FileDiff against the file's AI snapshots
// into ai_pure, ai_modified, or human_pure, while preserving agent vs completion source.
func ClassifyFile(diff FileDiff, snapshots []model.AISnapshotLine, opts Options) (model.FileStat, []model.LineAttribution) {
	stat, attrs, _ := ReclassifyWithPriorConsumed(diff, nil, snapshots, opts)
	return stat, attrs
}

// ClassifyFileWithConsumed is identical to ClassifyFile and also returns the IDs of consumed snapshots.
func ClassifyFileWithConsumed(diff FileDiff, snapshots []model.AISnapshotLine, opts Options) (model.FileStat, []model.LineAttribution, []int64) {
	return ReclassifyWithPriorConsumed(diff, nil, snapshots, opts)
}

// ReclassifyWithPrior re-evaluates a rewritten commit (amend, rebase, squash, cherry-pick)
// by combining inherited line attributions from prior commits with any fresh AI snapshots.
func ReclassifyWithPrior(
	diff FileDiff,
	priorLines []model.LineAttribution,
	extraSnapshots []model.AISnapshotLine,
	opts Options,
) (model.FileStat, []model.LineAttribution) {
	stat, attrs, _ := ReclassifyWithPriorConsumed(diff, priorLines, extraSnapshots, opts)
	return stat, attrs
}

// ReclassifyWithPriorConsumed combines prior commit line attributions with fresh working-tree
// AI snapshots and returns (FileStat, LineAttributions, consumedSnapshotIDs).
func ReclassifyWithPriorConsumed(
	diff FileDiff,
	priorLines []model.LineAttribution,
	extraSnapshots []model.AISnapshotLine,
	opts Options,
) (model.FileStat, []model.LineAttribution, []int64) {
	stat := model.FileStat{FilePath: diff.FilePath, OldFilePath: diff.OldFilePath, Language: DetectLanguage(diff.FilePath), TotalDeleted: diff.DeletedCount}
	if diff.IsBinary || len(diff.AddedLines) == 0 {
		return stat, nil, nil
	}
	pool := sources(extraSnapshots, priorLines)
	dst := targets(diff.AddedLines, opts.IgnoreBlankLines)
	attrs := make([]model.LineAttribution, len(dst))
	for i, d := range dst {
		attrs[i] = model.LineAttribution{
			FilePath: diff.FilePath, LineNumber: d.line.LineNumber,
			Fingerprint: d.fp, Normalized: d.norm,
			Category: model.CategoryHumanPure, Source: model.SourceHuman,
		}
	}
	var consumed []int64
	for _, m := range align(pool, dst, opts) {
		cat := model.CategoryAIPure
		lastSrc, lastDst := m.src, m.dst
		if m.join {
			lastSrc++
		}
		if m.split {
			lastDst++
		}
		for _, p := range pool[m.src : lastSrc+1] {
			if m.edited || p.inherited == model.CategoryAIModified {
				cat = model.CategoryAIModified
			}
			if p.snap.ID > 0 {
				consumed = append(consumed, p.snap.ID)
			}
		}
		ev := pool[m.src]
		s := matchedSnapshot(pool, m)
		if s.Source == "" {
			s.Source = model.SourceAgent
		}
		for j := m.dst; j <= lastDst; j++ {
			a := &attrs[j]
			a.Category, a.Source = cat, s.Source
			a.GenerationID, a.JoinedGenerationID = s.GenerationID, s.JoinedGenerationID
			a.ToolName, a.ModelName, a.SessionID = s.ToolName, s.ModelName, s.SessionID
			a.AuthorName, a.AuthorEmail, a.EmployeeID = ev.authorName, ev.authorEmail, ev.employeeID
			a.Similarity = math.Round(m.score*1000) / 1000
		}
	}
	for _, a := range attrs {
		accumulateStat(&stat, a)
	}
	return stat, attrs, consumed
}

// Recount recomputes the source breakdown after adding history evidence.
func Recount(stat *model.FileStat, attrs []model.LineAttribution) {
	*stat = model.FileStat{FilePath: stat.FilePath, OldFilePath: stat.OldFilePath, Language: stat.Language, TotalDeleted: stat.TotalDeleted}
	for _, a := range attrs {
		accumulateStat(stat, a)
	}
}

func accumulateStat(stat *model.FileStat, attr model.LineAttribution) {
	stat.TotalAdded++
	switch attr.Category {
	case model.CategoryAIPure:
		stat.AIPureLines++
		if attr.Source == model.SourceCompletion {
			stat.CompletionPureLines++
		} else {
			stat.AgentPureLines++
		}
	case model.CategoryAIModified:
		stat.AIModifiedLines++
		if attr.Source == model.SourceCompletion {
			stat.CompletionModLines++
		} else {
			stat.AgentModifiedLines++
		}
	default:
		stat.HumanPureLines++
	}
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// A formatting join consumes a header and a separate opening brace.
// Keep both generation IDs through subsequent splits and Git rewrites.
func matchedSnapshot(pool []evidence, m lineMatch) model.AISnapshotLine {
	s := pool[m.src].snap
	if m.join && s.Source == model.SourceAgent {
		brace := pool[m.src+1].snap
		if brace.Source == model.SourceAgent && brace.GenerationID != "" && brace.GenerationID != s.GenerationID {
			s.JoinedGenerationID = brace.GenerationID
		}
	}
	return s
}

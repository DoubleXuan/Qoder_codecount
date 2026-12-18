package store

import (
	"encoding/hex"
	"fmt"
	"time"

	"qoder-codecount/pkg/model"
)

// Split complete squash reports by original author. A filtered report must
// use the same units in overview, trend, CSV and language breakdowns.
const splitSquash = `c.reconcile_note LIKE 'gitlab_mr_squash%' AND c.total_added>0 AND
 (SELECT COUNT(*) FROM commit_lines l WHERE l.repo_name=c.repo_name AND l.commit_sha=c.commit_sha)=c.total_added`

const lineTotals = `
 COUNT(*) AS total_added,
 SUM(l.category='ai_pure') AS ai_pure_lines,
 SUM(l.category='ai_modified') AS ai_modified_lines,
 SUM(l.category='human_pure') AS human_pure_lines,
 SUM(l.category='ai_pure' AND l.source='agent') AS agent_pure_lines,
 SUM(l.category='ai_modified' AND l.source='agent') AS agent_modified_lines,
 SUM(l.category='ai_pure' AND l.source='completion') AS completion_pure_lines,
 SUM(l.category='ai_modified' AND l.source='completion') AS completion_mod_lines`

const authorUnits = `WITH units AS (
 SELECT c.repo_name,c.commit_sha,c.author_name,c.author_email,c.employee_id,
 c.total_added,c.ai_pure_lines,c.ai_modified_lines,c.human_pure_lines,
 c.agent_pure_lines,c.agent_modified_lines,c.completion_pure_lines,c.completion_mod_lines,c.total_deleted
 FROM commits c WHERE NOT (` + splitSquash + `)
 UNION ALL
 SELECT l.repo_name,l.commit_sha,MAX(l.author_name),l.author_email,MAX(l.employee_id),` + lineTotals + `,
 CASE WHEN l.author_email=c.author_email THEN c.total_deleted ELSE 0 END
 FROM commits c JOIN commit_lines l USING(repo_name,commit_sha)
 WHERE ` + splitSquash + ` GROUP BY l.repo_name,l.commit_sha,l.author_email
), attributed AS (
 SELECT u.*,c.status,c.branch,c.merged_to_main,c.committed_at,c.patch_id,c.commit_message,c.client_version,
 c.hook_events_seen,c.cherry_pick_from,c.reconcile_note
 FROM units u JOIN commits c USING(repo_name,commit_sha)
) `

// For a partial author search matching several people, list a commit only
// once, summing exactly those people's lines. Deletions have no line author.
func statsSource(f StatsFilter) (string, string) {
	if f.Author == "" {
		return "", "commits"
	}
	return authorUnits, "attributed"
}

const languageUnits = `WITH language_units AS (
 SELECT c.repo_name,c.commit_sha,c.author_name,c.author_email,c.employee_id,
 cf.language,cf.total_added,cf.ai_pure_lines,cf.ai_modified_lines,cf.human_pure_lines,
 cf.agent_pure_lines,cf.agent_modified_lines,cf.completion_pure_lines,cf.completion_mod_lines
 FROM commits c JOIN commit_files cf USING(repo_name,commit_sha)
 WHERE NOT (` + splitSquash + `)
 UNION ALL
 SELECT l.repo_name,l.commit_sha,MAX(l.author_name),l.author_email,MAX(l.employee_id),COALESCE(NULLIF(cf.language,''),'Unknown'),` + lineTotals + `
 FROM commits c JOIN commit_lines l USING(repo_name,commit_sha)
 LEFT JOIN commit_files cf ON cf.repo_name=l.repo_name AND cf.commit_sha=l.commit_sha AND cf.file_path=l.file_path
 WHERE ` + splitSquash + ` GROUP BY l.repo_name,l.commit_sha,l.author_email,cf.language
), attributed AS (
 SELECT u.*,c.status,c.branch,c.merged_to_main,c.committed_at
 FROM language_units u JOIN commits c USING(repo_name,commit_sha)
) `

const generationSchema = `
 CREATE TABLE IF NOT EXISTS agent_generations (
 repo_name TEXT NOT NULL,generation_id TEXT NOT NULL,branch TEXT NOT NULL,
 employee_id TEXT NOT NULL,author_email TEXT NOT NULL,author_name TEXT NOT NULL,
 generated_at TEXT NOT NULL, PRIMARY KEY(repo_name,generation_id)
 );
 CREATE INDEX IF NOT EXISTS idx_lines_joined_generation ON commit_lines(repo_name,joined_generation_id,commit_sha) WHERE joined_generation_id!='';
 CREATE INDEX IF NOT EXISTS idx_lines_generation ON commit_lines(repo_name,generation_id,commit_sha) WHERE generation_id!='';
`

func ValidBatch(b model.GenerationBatch) bool {
	if b.RepoName == "" || b.GeneratedAt.IsZero() || len(b.IDs) == 0 {
		return false
	}
	for _, id := range b.IDs {
		if len(id) != 32 {
			return false
		}
		if _, err := hex.DecodeString(id); err != nil {
			return false
		}
	}
	return true
}

func (s *Store) RecordGenerations(b model.GenerationBatch) error {
	if !ValidBatch(b) {
		return fmt.Errorf("invalid generation batch")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	add, err := tx.Prepare(`INSERT INTO agent_generations(repo_name,generation_id,branch,employee_id,author_email,author_name,generated_at)
 VALUES(?,?,?,?,?,?,?) ON CONFLICT(repo_name,generation_id) DO NOTHING`)
	if err != nil {
		return err
	}
	defer add.Close()
	ts := b.GeneratedAt.UTC().Format(time.RFC3339)
	for _, id := range b.IDs {
		if _, err := add.Exec(b.RepoName, id, b.Branch, b.EmployeeID, b.AuthorEmail, b.AuthorName, ts); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Filter the generation cohort by its original author and date, not by
// the eventual commit's date. Rewrites and repeated picks count once.
func (s *Store) generationStats(f StatsFilter, o *OverviewStats) error {
	merged := f.MergedOnly
	f.MergedOnly = false
	f.IncludeAll = true
	where, args := buildWhere(f)
	args = append([]any{merged}, args...)
	err := s.db.QueryRow(`
 SELECT COUNT(*),COALESCE(SUM(EXISTS(
 SELECT 1 FROM commit_lines l JOIN commits c USING(repo_name,commit_sha)
 WHERE ((l.repo_name=g.repo_name AND l.generation_id!='' AND l.generation_id=g.generation_id)
 OR (l.repo_name=g.repo_name AND l.joined_generation_id!='' AND l.joined_generation_id=g.generation_id))
 AND l.source='agent' AND l.category IN ('ai_pure','ai_modified')
 AND c.status='active' AND (NOT ? OR c.merged_to_main=1)
 AND c.reconcile_note NOT LIKE 'gitlab_mr_squash:%'
 )),0)
 FROM (SELECT *,generated_at AS committed_at FROM agent_generations) g WHERE `+where, args...).Scan(&o.Generated, &o.Adopted)
	if err != nil {
		return err
	}
	if o.Generated > 0 {
		rate := round1(100 * float64(o.Adopted) / float64(o.Generated))
		o.AdoptionPct = &rate
	}
	return nil
}

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"qoder-codecount/internal/server/reconcile"
	"qoder-codecount/pkg/attribution"
)

type gitlabWebhookPayload struct {
	ObjectKind        string `json:"object_kind"`
	Ref               string `json:"ref"`
	Before            string `json:"before"`
	After             string `json:"after"`
	Forced            bool   `json:"forced"`
	TotalCommitsCount int    `json:"total_commits_count"`
	Project           struct {
		ID                int    `json:"id"`
		PathWithNamespace string `json:"path_with_namespace"`
		DefaultBranch     string `json:"default_branch"`
	} `json:"project"`
	Commits []struct {
		ID string `json:"id"`
	} `json:"commits"`
	ObjectAttributes struct {
		IID             int    `json:"iid"`
		Title           string `json:"title"`
		State           string `json:"state"`
		Action          string `json:"action"`
		TargetBranch    string `json:"target_branch"`
		MergeCommitSHA  string `json:"merge_commit_sha"`
		SquashCommitSHA string `json:"squash_commit_sha"`
		Squash          bool   `json:"squash"`
		SquashOnMerge   bool   `json:"squash_on_merge"`
		LastCommit      struct {
			ID string `json:"id"`
		} `json:"last_commit"`
	} `json:"object_attributes"`
	// Optional custom/test fields allowing direct passing of MR source SHAs and squashed diff when GitLab API is unavailable
	SourceCommitSHAs []string `json:"source_commit_shas,omitempty"`
	MergeUnifiedDiff *string  `json:"merge_unified_diff,omitempty"`
}

func (s *Server) handleGitLabWebhook(w http.ResponseWriter, r *http.Request) {
	if s.cfg.GitLabSecret != "" {
		if r.Header.Get("X-Gitlab-Token") != s.cfg.GitLabSecret {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid gitlab webhook token"})
			return
		}
	}

	var payload gitlabWebhookPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 10<<20)).Decode(&payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}

	repoName := payload.Project.PathWithNamespace
	switch payload.ObjectKind {
	case "push":
		seen := make(map[string]bool)
		var shas []string
		addSHA := func(id string) {
			if id != "" && !seen[id] {
				seen[id] = true
				shas = append(shas, id)
			}
		}
		for _, c := range payload.Commits {
			addSHA(c.ID)
		}
		if payload.After != "" && strings.Trim(payload.After, "0") != "" {
			addSHA(payload.After)
		}
		// GitLab Push webhooks cap `commits` at 20 entries; when more commits were pushed to the
		// default branch and GitLab API credentials are configured, fetch the full range (#11).
		if payload.TotalCommitsCount > len(shas) &&
			s.cfg.GitLabURL != "" && s.cfg.GitLabToken != "" && payload.Project.ID > 0 &&
			strings.Trim(payload.After, "0") != "" {
			if branch, ok := strings.CutPrefix(payload.Ref, "refs/heads/"); ok && reconcile.IsDefaultBranch(branch, payload.Project.DefaultBranch) {
				extra, err := s.fetchGitLabPushCommits(payload.Project.ID, payload.Before, payload.After)
				if err != nil {
					writeJSON(w, http.StatusBadGateway, map[string]string{"error": "GitLab push commit range unavailable; retry webhook"})
					return
				}
				for _, id := range extra {
					addSHA(id)
				}
			}
		}
		var pushErr error
		branch, isBranch := strings.CutPrefix(payload.Ref, "refs/heads/")
		if isBranch && reconcile.IsDefaultBranch(branch, payload.Project.DefaultBranch) &&
			payload.Project.ID > 0 && s.cfg.GitLabToken != "" && s.cfg.GitLabURL != "" && strings.Trim(payload.Before, "0") != "" && strings.Trim(payload.After, "0") != "" && payload.After != payload.Before {
			known, e := s.store.WasOnMain(repoName, payload.Before)
			if e != nil {
				writeJSON(w, 500, map[string]string{"error": "cannot read main branch state"})
				return
			}
			if known || payload.Forced {
				// Reverse merge-base comparison contains only commits lost by
				// the push. Verify the live tip before retiring any membership.
				removed, e := s.fetchGitLabPushCommits(payload.Project.ID, payload.After, payload.Before)
				if e != nil {
					writeJSON(w, 502, map[string]string{"error": "cannot verify previous main history"})
					return
				}
				if len(removed) > 0 {
					current, e := s.branchTip(payload.Project.ID, branch)
					if e != nil {
						writeJSON(w, 502, map[string]string{"error": "cannot verify live main tip"})
						return
					}
					if current != payload.After {
						writeJSON(w, 200, map[string]string{"status": "ignored", "reason": "stale branch update"})
						return
					}
					pushErr = s.store.UpdateMainBranch(repoName, shas, removed)
					if pushErr == nil {
						pushErr = s.store.RecordGitLabEvent("push", repoName, payload.Ref, fmt.Sprintf("%d added, %d removed", len(shas), len(removed)))
					}
					if pushErr != nil {
						writeJSON(w, 500, map[string]string{"error": pushErr.Error()})
						return
					}
					writeJSON(w, 200, map[string]any{"status": "ok", "event": "push", "commits": len(shas), "removed": len(removed)})
					return
				}
			}
		}
		if err := reconcile.ReconcileGitLabPush(s.store, repoName, payload.Ref, payload.Project.DefaultBranch, shas); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "event": "push", "commits": len(shas)})

	case "merge_request":
		attrs := payload.ObjectAttributes
		if attrs.State != "merged" && attrs.Action != "merge" {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ignored", "reason": "mr not merged"})
			return
		}
		sourceSHAs := payload.SourceCommitSHAs
		if len(sourceSHAs) == 0 && s.cfg.GitLabURL != "" && s.cfg.GitLabToken != "" && payload.Project.ID > 0 && attrs.IID > 0 {
			var err error
			sourceSHAs, err = s.fetchGitLabMRCommits(payload.Project.ID, attrs.IID)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "GitLab MR commit list unavailable; retry webhook"})
				return
			}
		}
		if len(sourceSHAs) == 0 && attrs.LastCommit.ID != "" {
			sourceSHAs = []string{attrs.LastCommit.ID}
		}

		// A merge commit alone is not evidence of a squash. GitLab can also
		// create both a squash commit and a separate merge commit.
		squash := attrs.Squash || attrs.SquashOnMerge || attrs.SquashCommitSHA != "" || payload.MergeUnifiedDiff != nil
		finalSHA := attrs.SquashCommitSHA
		if finalSHA == "" {
			finalSHA = attrs.MergeCommitSHA
		}
		if squash && finalSHA == "" {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "missing squash SHA; retry webhook"})
			return
		}
		var squashDiffs []attribution.FileDiff
		if payload.MergeUnifiedDiff != nil {
			squashDiffs = attribution.ParseUnifiedDiff(*payload.MergeUnifiedDiff)
			if len(squashDiffs) == 0 {
				if strings.TrimSpace(*payload.MergeUnifiedDiff) != "" {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid merge diff"})
					return
				}
				squashDiffs = []attribution.FileDiff{}
			}
		} else if squash && s.cfg.GitLabURL != "" && s.cfg.GitLabToken != "" && payload.Project.ID > 0 {
			var err error
			squashDiffs, err = s.fetchGitLabCommitDiffs(payload.Project.ID, finalSHA)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "GitLab merge diff unavailable; retry webhook"})
				return
			}
		}

		summary := fmt.Sprintf("%s (%d sources, squash=%t)", finalSHA, len(sourceSHAs), squash)
		err := s.store.RecordGitLabEvent("merge_request", repoName, attrs.TargetBranch, summary)
		if err == nil && reconcile.IsDefaultBranch(attrs.TargetBranch, payload.Project.DefaultBranch) {
			merged := []string{finalSHA}
			if attrs.MergeCommitSHA != finalSHA {
				merged = append(merged, attrs.MergeCommitSHA)
			}
			if !squash || squashDiffs == nil {
				// With no final diff we estimate using source reports. Remember
				// membership even for source reports that are still offline.
				merged = append(merged, sourceSHAs...)
			}
			err = s.store.MarkMergedToMain(repoName, merged)
		}
		if err == nil && squash {
			// payload.user is the merger, not the author of the source code.
			err = reconcile.ReconcileGitLabMRMerge(s.store, repoName, attrs.TargetBranch,
				finalSHA, "", "", attrs.Title, sourceSHAs, squashDiffs)
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "event": "merge_request", "source_commits": len(sourceSHAs)})

	default:
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored", "event": payload.ObjectKind})
	}
}

// gitLabHTTPClient refuses cross-origin redirects so PRIVATE-TOKEN can never leak to another service (#16).
func gitLabHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many GitLab redirects")
			}
			if len(via) > 0 && (!strings.EqualFold(req.URL.Host, via[0].URL.Host) || !strings.EqualFold(req.URL.Scheme, via[0].URL.Scheme)) {
				return fmt.Errorf("refusing cross-origin GitLab redirect to %s", req.URL.Host)
			}
			return nil
		},
	}
}

// Fetch complete lists or return an error before any source commits are superseded.
func gitLabPages[T any](s *Server, endpoint string) ([]T, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	client := gitLabHTTPClient()
	base := strings.TrimRight(s.cfg.GitLabURL, "/") + endpoint
	var all []T
	for page := 1; ; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"&page="+strconv.Itoa(page), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("PRIVATE-TOKEN", s.cfg.GitLabToken)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		var rows []T
		err = json.NewDecoder(resp.Body).Decode(&rows)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || err != nil || rows == nil {
			return nil, fmt.Errorf("invalid GitLab list (HTTP %d)", resp.StatusCode)
		}
		all = append(all, rows...)
		next := resp.Header.Get("X-Next-Page")
		if next == "" {
			return all, nil
		}
		if next != strconv.Itoa(page+1) {
			return nil, fmt.Errorf("invalid GitLab pagination")
		}
	}
}

func (s *Server) fetchGitLabPushCommits(projectID int, beforeSHA, afterSHA string) ([]string, error) {
	if strings.Trim(beforeSHA, "0") != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		u := fmt.Sprintf("%s/api/v4/projects/%d/repository/compare?from=%s&to=%s",
			strings.TrimRight(s.cfg.GitLabURL, "/"), projectID, url.QueryEscape(beforeSHA), url.QueryEscape(afterSHA))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("PRIVATE-TOKEN", s.cfg.GitLabToken)
		resp, err := gitLabHTTPClient().Do(req)
		if err != nil {
			return nil, err
		}
		var cmp struct {
			Timeout bool `json:"compare_timeout"`
			Commits []struct {
				ID string `json:"id"`
			} `json:"commits"`
		}
		err = json.NewDecoder(resp.Body).Decode(&cmp)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || err != nil || cmp.Timeout || cmp.Commits == nil {
			return nil, fmt.Errorf("GitLab compare API failed (HTTP %d)", resp.StatusCode)
		}
		var out []string
		for _, c := range cmp.Commits {
			if c.ID != "" {
				out = append(out, c.ID)
			}
		}
		return out, nil
	}
	// Fallback for newly created branch (`before` == 0000...): fetch latest commits up to cap
	type commit struct {
		ID string `json:"id"`
	}
	commits, err := gitLabPages[commit](s, fmt.Sprintf("/api/v4/projects/%d/repository/commits?ref_name=%s&per_page=100", projectID, url.QueryEscape(afterSHA)))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range commits {
		if c.ID != "" {
			out = append(out, c.ID)
		}
	}
	return out, nil
}

func (s *Server) fetchGitLabMRCommits(projectID, mrIID int) ([]string, error) {
	type commit struct {
		ID string `json:"id"`
	}
	commits, err := gitLabPages[commit](s, fmt.Sprintf("/api/v4/projects/%d/merge_requests/%d/commits?per_page=100", projectID, mrIID))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range commits {
		if c.ID != "" {
			out = append(out, c.ID)
		}
	}
	return out, nil
}

func (s *Server) fetchGitLabCommitDiffs(projectID int, commitSHA string) ([]attribution.FileDiff, error) {
	type entry struct {
		OldPath     string `json:"old_path"`
		NewPath     string `json:"new_path"`
		Diff        string `json:"diff"`
		RenamedFile bool   `json:"renamed_file"`
		DeletedFile bool   `json:"deleted_file"`
		TooLarge    bool   `json:"too_large"`
		Collapsed   bool   `json:"collapsed"`
	}
	entries, err := gitLabPages[entry](s, fmt.Sprintf("/api/v4/projects/%d/repository/commits/%s/diff?per_page=100&unidiff=true", projectID, url.PathEscape(commitSHA)))
	if err != nil {
		return nil, err
	}
	var raw strings.Builder
	for _, e := range entries {
		if e.TooLarge || e.Collapsed {
			return nil, fmt.Errorf("incomplete GitLab diff")
		}
		if e.Diff == "" && !e.RenamedFile {
			continue
		}
		oldP := e.OldPath
		if oldP == "" {
			oldP = e.NewPath
		}
		plusTarget := "b/" + e.NewPath
		if e.DeletedFile {
			plusTarget = "/dev/null"
		}
		fmt.Fprintf(&raw, "diff --git a/%s b/%s\n", oldP, e.NewPath)
		if e.RenamedFile || (oldP != "" && e.NewPath != "" && oldP != e.NewPath) {
			fmt.Fprintf(&raw, "rename from %s\nrename to %s\n", oldP, e.NewPath)
		}
		if e.Diff != "" {
			fmt.Fprintf(&raw, "--- a/%s\n+++ %s\n%s\n", oldP, plusTarget, e.Diff)
		}
	}
	if raw.Len() == 0 {
		return []attribution.FileDiff{}, nil
	}
	return attribution.ParseUnifiedDiff(raw.String()), nil
}

func (s *Server) branchTip(project int, branch string) (string, error) {
	endpoint := fmt.Sprintf("%s/api/v4/projects/%d/repository/branches/%s", strings.TrimRight(s.cfg.GitLabURL, "/"), project, url.PathEscape(branch))
	req, e := http.NewRequest(http.MethodGet, endpoint, nil)
	if e != nil {
		return "", e
	}
	req.Header.Set("PRIVATE-TOKEN", s.cfg.GitLabToken)
	resp, e := gitLabHTTPClient().Do(req)
	if e != nil {
		return "", e
	}
	defer resp.Body.Close()
	var b struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&b) != nil || b.Commit.ID == "" {
		return "", fmt.Errorf("invalid GitLab branch")
	}
	return b.Commit.ID, nil
}

package uploader

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qoder-codecount/internal/client/config"
	"qoder-codecount/internal/client/gitutil"
	"qoder-codecount/internal/client/store"
	"qoder-codecount/pkg/model"
)

var (
	retrierMu      sync.RWMutex
	rewriteRetrier func(*store.Store, config.Config)
)

// RegisterRewriteRetrier registers a callback executed at the start of Flush to retry
// any unfinished post-rewrite inspections before orphan commit GC runs (#8).
func RegisterRewriteRetrier(fn func(*store.Store, config.Config)) {
	retrierMu.Lock()
	rewriteRetrier = fn
	retrierMu.Unlock()
}

// ReconcileOrphanedCommits scans recent active local commits in the background flush worker
// and marks commits abandoned via `git reset --hard` or `git pull -f` as superseded without
// adding a single millisecond of latency to `git commit`.
func ReconcileOrphanedCommits(st *store.Store) {
	since := time.Now().Add(-7 * 24 * time.Hour).Unix()
	roots, err := st.ListRecentActiveRepoRoots(since, 5)
	if err != nil || len(roots) == 0 {
		return
	}
	for _, repoRoot := range roots {
		info, err := os.Stat(filepath.FromSlash(repoRoot))
		if err != nil || !info.IsDir() {
			continue
		}
		currentRepoName := gitutil.NormalizeRepoName(gitutil.RemoteURL(repoRoot), repoRoot)
		pendingOld, err := st.PendingRewriteOldSHAs(repoRoot)
		if err != nil {
			continue
		}

		refs, err := st.ListRecentActiveCommits(repoRoot, since, 30)
		if err != nil || len(refs) == 0 {
			continue
		}
		var candidates []string
		for _, ref := range refs {
			if ref.CommitSHA == "" || pendingOld[ref.CommitSHA] {
				continue
			}
			if ref.RepoName != "" && ref.RepoName != currentRepoName {
				// Directory was reused/re-cloned for a different repository (#4).
				continue
			}
			candidates = append(candidates, ref.CommitSHA)
		}
		orphaned := gitutil.FindOrphanedCommits(repoRoot, candidates, func(sha string) []string {
			rec, err := st.GetCommitRecordInRepo(repoRoot, sha)
			if err != nil || rec == nil {
				return nil
			}
			return rec.ParentSHAs
		})
		var authorEmail string
		var mappings []model.RewriteMapping
		for _, sha := range orphaned {
			// Confirm the stored report's repository before retiring anything.
			rec, err := st.GetCommitRecordInRepo(repoRoot, sha)
			if err != nil || rec == nil || (rec.RepoName != "" && rec.RepoName != currentRepoName) {
				continue
			}
			if len(mappings) == 0 {
				authorEmail = rec.AuthorEmail
			}
			mappings = append(mappings, model.RewriteMapping{OldSHA: sha, NewSHA: "abandoned"})
		}
		if len(mappings) == 0 {
			continue
		}
		_ = st.Publish(repoRoot, nil, nil, model.RewriteReport{
			Reason:      "abandoned_local",
			RepoName:    currentRepoName,
			AuthorEmail: authorEmail,
			Mappings:    mappings,
			ReportedAt:  time.Now(),
		}, nil, nil)
	}
}

const (
	gzipThresholdBytes    = 64 << 10 // Compress payloads > 64 KiB so large commits keep full line evidence (#7)
	maxUploadPayloadBytes = 8 << 20  // 8 MiB compressed/wire client safety cap
)

func gzipBytes(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func compactReportLines(r *model.CommitReport) {
	for i := range r.Lines {
		r.Lines[i].Normalized = ""
		r.Lines[i].ModelName = ""
		r.Lines[i].SessionID = ""
	}
}

// uploadBody strips any legacy `repo_url` fields, gzip-compresses large payloads (>64 KiB)
// so multi-megabyte commits retain 100% of per-line Squash attribution evidence (#7), and only
// strips raw Normalized source text (while preserving line Fingerprints!) if compressed data still exceeds 8 MiB.
func uploadBody(item store.QueueItem) ([]byte, bool, error) {
	data := []byte(item.PayloadJSON)
	if bytes.Contains(data, []byte(`"repo_url"`)) {
		if item.Endpoint == "/api/v1/rewrites" {
			var rw model.RewriteReport
			if err := json.Unmarshal(data, &rw); err != nil {
				return nil, false, err
			}
			out, err := json.Marshal(&rw)
			if err != nil {
				return nil, false, err
			}
			data = out
		} else {
			var report model.CommitReport
			if err := json.Unmarshal(data, &report); err != nil {
				return nil, false, err
			}
			out, err := json.Marshal(&report)
			if err != nil {
				return nil, false, err
			}
			data = out
		}
	}
	if item.Endpoint == "/api/v1/generations" && len(data) > gzipThresholdBytes {
		gz, err := gzipBytes(data)
		return gz, true, err
	}
	if len(data) <= gzipThresholdBytes {
		return data, false, nil
	}
	gz, err := gzipBytes(data)
	if err == nil && len(gz) <= maxUploadPayloadBytes {
		return gz, true, nil
	}

	// Fallback for ultra-massive commits (>8 MiB even after gzip): drop raw Normalized strings
	// while keeping compact per-line Fingerprints & Categories intact for Squash reconciliation!
	if item.Endpoint == "/api/v1/rewrites" {
		var rw model.RewriteReport
		if err := json.Unmarshal(data, &rw); err != nil {
			return nil, false, err
		}
		for i := range rw.NewCommits {
			compactReportLines(&rw.NewCommits[i])
		}
		compactJSON, err := json.Marshal(&rw)
		if err != nil {
			return nil, false, err
		}
		if gz2, err := gzipBytes(compactJSON); err == nil && len(gz2) <= maxUploadPayloadBytes {
			return gz2, true, nil
		}
		for i := range rw.NewCommits {
			rw.NewCommits[i].Lines = nil
		}
		finalJSON, err := json.Marshal(&rw)
		if err != nil {
			return nil, false, err
		}
		gz3, err := gzipBytes(finalJSON)
		return gz3, true, err
	}

	var report model.CommitReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, false, err
	}
	compactReportLines(&report)
	compactJSON, err := json.Marshal(&report)
	if err != nil {
		return nil, false, err
	}
	if gz2, err := gzipBytes(compactJSON); err == nil && len(gz2) <= maxUploadPayloadBytes {
		return gz2, true, nil
	}
	report.Lines = nil
	finalJSON, err := json.Marshal(&report)
	if err != nil {
		return nil, false, err
	}
	gz3, err := gzipBytes(finalJSON)
	return gz3, true, err
}

// Flush retries pending rewrites, reconciles orphaned local commits, and sends all ready items in the upload queue.
func Flush(st *store.Store, cfg config.Config) (sent int, failed int, err error) {
	retrierMu.RLock()
	retrier := rewriteRetrier
	retrierMu.RUnlock()
	if retrier != nil {
		retrier(st, cfg)
	}
	ReconcileOrphanedCommits(st)
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	if baseURL == "" {
		return 0, 0, nil
	}
	client := &http.Client{Timeout: 10 * time.Second}
	generationUnsupported := false
	transportFailures := 0
	for {
		items, err := st.PendingUploads(50)
		if err != nil {
			return sent, failed, err
		}
		for i, item := range items {
			// A pre-0.3.7 server may not have this optional endpoint. Park
			// old events for an explicit retry without blocking commit uploads.
			generation := item.Endpoint == "/api/v1/generations"
			if generation && generationUnsupported {
				if err := st.MarkUploadPermanentFailure(item.ID, "HTTP 404: generation endpoint unavailable"); err != nil {
					return sent, failed, err
				}
				failed++
				continue
			}
			url := baseURL + item.Endpoint
			payload, gzipped, encErr := uploadBody(item)
			if encErr != nil {
				_ = st.MarkUploadFailed(item.ID, item.Attempts, encErr.Error())
				failed++
				continue
			}
			req, reqErr := http.NewRequest(http.MethodPost, url, bytes.NewReader(payload))
			if reqErr != nil {
				_ = st.MarkUploadFailed(item.ID, item.Attempts, reqErr.Error())
				failed++
				continue
			}
			req.Header.Set("Content-Type", "application/json")
			if gzipped {
				req.Header.Set("Content-Encoding", "gzip")
			}
			req.Header.Set("User-Agent", "qoder-codecount/"+config.ClientVersion)
			if cfg.APIToken != "" {
				req.Header.Set("Authorization", "Bearer "+cfg.APIToken)
			}

			resp, doErr := client.Do(req)
			if doErr != nil {
				failed++
				if err := st.MarkUploadFailed(item.ID, item.Attempts, doErr.Error()); err != nil {
					return sent, failed, err
				}
				// Every item uses the same server. Avoid 50 consecutive
				// request timeouts when a laptop is off the intranet.
				transportFailures++
				if transportFailures >= 2 {
					return sent, failed, st.ReleaseUnsent(items[i+1:])
				}
				continue
			}
			transportFailures = 0
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			_ = resp.Body.Close()

			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				if err := st.MarkUploadDone(item.ID); err != nil {
					return sent, failed, err
				}
				sent++
			} else if generation && resp.StatusCode == http.StatusNotFound {
				generationUnsupported = true
				if err := st.MarkUploadPermanentFailure(item.ID, "HTTP 404: generation endpoint unavailable"); err != nil {
					return sent, failed, err
				}
				failed++
			} else if resp.StatusCode == http.StatusRequestEntityTooLarge || resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
				// Park permanent rejection in status='failed' (visible & recoverable via RetryFailedUploads)
				// instead of deleting the payload or blocking healthy items behind it (#7).
				_ = st.MarkUploadPermanentFailure(item.ID, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
				failed++
			} else {
				_ = st.MarkUploadFailed(item.ID, item.Attempts, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
				failed++
			}
		}
		if len(items) < 50 || failed > 0 {
			return sent, failed, nil
		}
	}
}

// SpawnBackgroundFlush launches `qoder-codecount flush` asynchronously so hooks never block Git or Qoder.
func SpawnBackgroundFlush(cfg config.Config) {
	if strings.TrimSpace(cfg.ServerURL) == "" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	// Never recursively spawn when running inside `go test` binaries (*.test / *.test.exe)
	base := strings.ToLower(exe)
	if strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe") {
		return
	}
	cmd := exec.Command(exe, "flush")
	cmd.Env = gitutil.CleanGitEnv()
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	configureDetachedProcess(cmd)
	if err := cmd.Start(); err == nil && cmd.Process != nil {
		_ = cmd.Process.Release()
	}
}

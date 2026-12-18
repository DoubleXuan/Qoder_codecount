package api

import (
	"compress/gzip"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"qoder-codecount/internal/server/reconcile"
	"qoder-codecount/internal/server/store"
	"qoder-codecount/internal/server/web"
	"qoder-codecount/pkg/model"
)

// ServerConfig holds runtime options for the HTTP API server.
type ServerConfig struct {
	APIToken     string
	AdminToken   string
	ReadToken    string
	GitLabSecret string
	GitLabURL    string
	GitLabToken  string
}

// Server wraps the HTTP handler and SQLite store.
type Server struct {
	store *store.Store
	cfg   ServerConfig
	mux   *http.ServeMux
}

// New creates a configured API & Dashboard HTTP server.
func New(st *store.Store, cfg ServerConfig) *Server {
	// Dashboard access is opt-in protected, independent of ingestion and administration.
	// AdminToken separates manual commit supersede privilege from employee client upload tokens (#9);
	// when omitted, it falls back to APIToken for backward compatibility.
	if cfg.AdminToken == "" {
		cfg.AdminToken = cfg.APIToken
	}
	s := &Server{
		store: st,
		cfg:   cfg,
		mux:   http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Cache-Control", "no-store")
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	// Client ingestion endpoints
	s.mux.HandleFunc("POST /api/v1/generations", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var batch model.GenerationBatch
		if err := decodeRequestJSON(w, r, &batch); err != nil || !store.ValidBatch(batch) {
			writeJSON(w, 400, map[string]string{"error": "invalid generation batch"})
			return
		}
		if err := s.store.RecordGenerations(batch); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]string{"status": "ok"})
	}))
	s.mux.HandleFunc("POST /api/v1/commits", s.requireAuth(s.handleIngestCommit))
	s.mux.HandleFunc("POST /api/v1/rewrites", s.requireAuth(s.handleIngestRewrite))

	// GitLab Webhook endpoint
	if s.cfg.GitLabSecret != "" || s.cfg.APIToken == "" {
		s.mux.HandleFunc("POST /api/v1/webhooks/gitlab", s.handleGitLabWebhook)
	}

	// Analytics & Dashboard API
	read := func(path string, handler http.HandlerFunc) {
		s.mux.HandleFunc("GET /api/v1/stats/"+path, requireToken(s.cfg.ReadToken, handler))
	}
	read("overview", s.handleOverview)
	read("repos", s.handleByRepo)
	read("authors", s.handleByAuthor)
	read("languages", s.handleByLanguage)
	read("trend", s.handleTrend)
	read("commits", s.handleCommits)
	read("commits/{sha}", s.handleCommitDetail)
	read("export.csv", s.handleExportCSV)
	s.mux.HandleFunc("POST /api/v1/stats/commits/{sha}/supersede", requireToken(s.cfg.AdminToken, s.handleSupersedeCommit))

	// Embedded zero-CDN dashboard
	staticFS, err := fs.Sub(web.StaticFS, "static")
	if err == nil {
		s.mux.Handle("/", http.FileServer(http.FS(staticFS)))
	}
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return requireToken(s.cfg.APIToken, next)
}

func requireToken(token string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func decodeRequestJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	limited := http.MaxBytesReader(w, r.Body, 10<<20)
	defer limited.Close()
	var reader io.Reader = limited
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(limited)
		if err != nil {
			return err
		}
		defer gz.Close()
		reader = io.LimitReader(gz, 64<<20)
	}
	return json.NewDecoder(reader).Decode(dst)
}

func (s *Server) handleIngestCommit(w http.ResponseWriter, r *http.Request) {
	var report model.CommitReport
	if err := decodeRequestJSON(w, r, &report); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if report.CommitSHA == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "commit_sha is required"})
		return
	}
	saved, err := reconcile.IngestCommit(s.store, report)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"commit_sha":     saved.CommitSHA,
		"ai_pure_lines":  saved.AIPureLines,
		"ai_mod_lines":   saved.AIModifiedLines,
		"human_lines":    saved.HumanPureLines,
		"reconcile_note": saved.ReconcileNote,
	})
}

func (s *Server) handleIngestRewrite(w http.ResponseWriter, r *http.Request) {
	var rw model.RewriteReport
	if err := decodeRequestJSON(w, r, &rw); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if err := reconcile.IngestRewrite(s.store, rw); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"mappings": len(rw.Mappings),
	})
}

func parseFilter(r *http.Request) store.StatsFilter {
	q := r.URL.Query()
	return store.StatsFilter{
		Repo:               strings.TrimSpace(q.Get("repo")),
		Branch:             strings.TrimSpace(q.Get("branch")),
		Author:             strings.TrimSpace(q.Get("author")),
		Since:              strings.TrimSpace(q.Get("since")),
		Until:              strings.TrimSpace(q.Get("until")),
		MergedOnly:         q.Get("merged_only") == "true" || q.Get("merged_only") == "1",
		IncludeGenerations: q.Get("include_generations") == "1",
		IncludeAll:         q.Get("include_superseded") == "true" || q.Get("include_superseded") == "1",
	}
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	data, err := s.store.QueryOverview(parseFilter(r))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, data)
}

func (s *Server) handleByRepo(w http.ResponseWriter, r *http.Request) {
	data, err := s.store.QueryByRepo(parseFilter(r))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if data == nil {
		data = []store.GroupStat{}
	}
	writeJSON(w, http.StatusOK, data)
}

func (s *Server) handleByAuthor(w http.ResponseWriter, r *http.Request) {
	data, err := s.store.QueryByAuthor(parseFilter(r))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if data == nil {
		data = []store.GroupStat{}
	}
	writeJSON(w, http.StatusOK, data)
}

func (s *Server) handleByLanguage(w http.ResponseWriter, r *http.Request) {
	data, err := s.store.QueryByLanguage(parseFilter(r))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if data == nil {
		data = []store.GroupStat{}
	}
	writeJSON(w, http.StatusOK, data)
}

func (s *Server) handleTrend(w http.ResponseWriter, r *http.Request) {
	data, err := s.store.QueryTrend(parseFilter(r))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if data == nil {
		data = []store.TrendPoint{}
	}
	writeJSON(w, http.StatusOK, data)
}

func (s *Server) handleCommits(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if limit <= 0 {
		limit = 50
	}
	data, err := s.store.QueryCommits(parseFilter(r), limit, offset)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if data == nil {
		data = []model.CommitReport{}
	}
	writeJSON(w, http.StatusOK, data)
}

func (s *Server) handleCommitDetail(w http.ResponseWriter, r *http.Request) {
	sha := strings.TrimSpace(r.PathValue("sha"))
	if sha == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "commit sha is required"})
		return
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	commit, err := s.store.GetCommitInRepo(repo, sha)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if commit == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "commit not found"})
		return
	}
	if commit.Files == nil {
		commit.Files = []model.FileStat{}
	}
	if commit.Lines == nil {
		commit.Lines = []model.LineAttribution{}
	}
	writeJSON(w, http.StatusOK, commit)
}

func (s *Server) handleSupersedeCommit(w http.ResponseWriter, r *http.Request) {
	sha := strings.TrimSpace(r.PathValue("sha"))
	if sha == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "commit sha is required"})
		return
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	var body struct {
		Reason string `json:"reason"`
		Repo   string `json:"repo"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body)
	if repo == "" {
		repo = strings.TrimSpace(body.Repo)
	}
	note := "manual_rollback"
	if strings.TrimSpace(body.Reason) != "" {
		note = "manual:" + strings.TrimSpace(body.Reason)
	}
	if err := s.store.MarkSupersededInRepo(repo, sha, note); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"commit_sha": sha,
		"reconcile":  note,
	})
}

func (s *Server) handleExportCSV(w http.ResponseWriter, r *http.Request) {
	// Spool privately so a slow download cannot hold the only DB connection,
	// or receive a successful but incomplete file if the query fails.
	file, err := os.CreateTemp("", "codecount-*.csv")
	if err != nil {
		http.Error(w, "cannot create export", http.StatusInternalServerError)
		return
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write([]byte{0xEF, 0xBB, 0xBF}); err != nil {
		http.Error(w, "cannot write export", http.StatusInternalServerError)
		return
	}
	cw := csv.NewWriter(file)
	_ = cw.Write([]string{
		"CommitSHA", "Repo", "Branch", "AuthorName", "AuthorEmail", "EmployeeID",
		"CommittedAt", "Status", "MergedToMain", "TotalAdded",
		"AIPureLines", "AIModifiedLines", "HumanPureLines",
		"AgentPureLines", "AgentModifiedLines", "CompletionPureLines", "CompletionModifiedLines",
		"ReconcileNote", "Message",
	})
	err = s.store.ExportCommits(parseFilter(r), func(c model.CommitReport) error {
		if err := r.Context().Err(); err != nil {
			return err
		}
		return cw.Write([]string{
			sanitizeCSVCell(c.CommitSHA), sanitizeCSVCell(c.RepoName), sanitizeCSVCell(c.Branch),
			sanitizeCSVCell(c.AuthorName), sanitizeCSVCell(c.AuthorEmail), sanitizeCSVCell(c.EmployeeID),
			c.CommittedAt.Format("2006-01-02 15:04:05"), sanitizeCSVCell(string(c.Status)), fmt.Sprintf("%v", c.MergedToMain),
			strconv.Itoa(c.TotalAdded),
			strconv.Itoa(c.AIPureLines), strconv.Itoa(c.AIModifiedLines), strconv.Itoa(c.HumanPureLines),
			strconv.Itoa(c.AgentPureLines), strconv.Itoa(c.AgentModifiedLines),
			strconv.Itoa(c.CompletionPureLines), strconv.Itoa(c.CompletionModLines),
			sanitizeCSVCell(c.ReconcileNote), sanitizeCSVCell(c.CommitMessage),
		})
	})
	cw.Flush()
	if err != nil || cw.Error() != nil {
		http.Error(w, "cannot export commits", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="qoder-codecount-report.csv"`)
	http.ServeContent(w, r, "report.csv", time.Time{}, file)
}

func sanitizeCSVCell(s string) string {
	trimmed := strings.TrimLeft(s, " ")
	if trimmed == "" {
		return s
	}
	switch trimmed[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

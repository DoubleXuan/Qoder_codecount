package main

import (
	"flag"
	"log"
	"net"
	"net/http"
	"os"

	"qoder-codecount/internal/server/api"
	"qoder-codecount/internal/server/store"
)

func main() {
	listen := flag.String("listen", envOrDefault("CODECOUNT_LISTEN", ":9090"), "HTTP listen address")
	dbPath := flag.String("db", envOrDefault("CODECOUNT_DB", "./data/codecount-server.db"), "SQLite database path")
	apiToken := flag.String("token", os.Getenv("CODECOUNT_API_TOKEN"), "Bearer token for client ingestion (required off loopback)")
	adminToken := flag.String("admin-token", os.Getenv("CODECOUNT_ADMIN_TOKEN"), "Optional separate admin token for superseding commits (defaults to --token)")
	readToken := flag.String("read-token", os.Getenv("CODECOUNT_READ_TOKEN"), "Optional dashboard read token (default: no authentication for reads)")
	gitlabSecret := flag.String("gitlab-secret", os.Getenv("CODECOUNT_GITLAB_SECRET"), "Optional X-Gitlab-Token secret")
	gitlabURL := flag.String("gitlab-url", os.Getenv("CODECOUNT_GITLAB_URL"), "Optional GitLab base URL for MR commit lookup")
	gitlabToken := flag.String("gitlab-token", os.Getenv("CODECOUNT_GITLAB_TOKEN"), "Optional GitLab API PRIVATE-TOKEN")
	flag.Parse()

	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		log.Fatal(err)
	}
	if *apiToken == "" && (!net.ParseIP(host).IsLoopback() || *readToken != "" || *adminToken != "") {
		log.Fatal("set CODECOUNT_API_TOKEN or --token; unauthenticated development requires a loopback IP such as 127.0.0.1:9090")
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		log.Fatalf("failed to open sqlite db %s: %v", *dbPath, err)
	}
	defer st.Close()

	srv := api.New(st, api.ServerConfig{
		APIToken:     *apiToken,
		AdminToken:   *adminToken,
		ReadToken:    *readToken,
		GitLabSecret: *gitlabSecret,
		GitLabURL:    *gitlabURL,
		GitLabToken:  *gitlabToken,
	})

	log.Printf("qoder-codecount-server listening on %s (db=%s)", *listen, *dbPath)
	if err := http.ListenAndServe(*listen, srv); err != nil {
		log.Fatalf("server exited: %v", err)
	}
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

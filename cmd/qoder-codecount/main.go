package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"qoder-codecount/internal/client/config"
	"qoder-codecount/internal/client/dsh"
	"qoder-codecount/internal/client/hook"
	"qoder-codecount/internal/client/installer"
	"qoder-codecount/internal/client/store"
	"qoder-codecount/internal/client/uploader"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "hook":
		err = runQoderHook(args)
	case "record-completion":
		err = runRecordCompletion()
	case "git-hook":
		err = runGitHook(args)
	case "flush":
		err = runFlush(args)
	case "status":
		err = runStatus()
	case "doctor":
		err = runDoctor()
	case "stats":
		err = runStats(args)
	case "install":
		err = runInstall(args)
	case "uninstall":
		err = installer.Uninstall()
	case "dsh":
		err = runDSH(args)
	case "version", "-v", "--version":
		fmt.Printf("qoder-codecount %s\n", config.ClientVersion)
		return
	default:
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "qoder-codecount %s: %v\n", cmd, err)
		os.Exit(1)
	}
}

func openClientEnv() (config.Config, *store.Store, error) {
	cfg, err := config.Load()
	if err != nil {
		return cfg, nil, err
	}
	st, err := openStore()
	return cfg, st, err
}

func openStore() (*store.Store, error) {
	dbPath, err := config.DBPath()
	if err != nil {
		return nil, err
	}
	return store.Open(dbPath)
}

func runQoderHook(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: qoder-codecount hook <pre-tool|post-tool>")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	var parsed hook.ParsedHookInput
	if args[0] == "pre-tool" || args[0] == "post-tool" {
		parsed, err = hook.ReadToolEvent(cfg, args[0], os.Stdin)
		if err != nil || parsed.ReadOnly() {
			return err
		}
	}
	st, err := openStore()
	if err != nil {
		return err
	}
	defer st.Close()

	switch args[0] {
	case "prompt-submit":
		return hook.HandlePromptSubmit(st, cfg, os.Stdin)
	case "pre-tool":
		return parsed.PreTool(st, cfg)
	case "post-tool":
		return parsed.PostTool(st, cfg)
	case "stop":
		err := hook.HandleStop(st, cfg, os.Stdin)
		// A turn with no commit still contributes to the generation cohort.
		if cfg.EnableGenerationTracking && err == nil {
			uploader.SpawnBackgroundFlush(cfg)
		}
		return err
	default:
		return fmt.Errorf("unknown hook event %q", args[0])
	}
}

func runRecordCompletion() error {
	cfg, st, err := openClientEnv()
	if err != nil {
		return err
	}
	defer st.Close()
	return hook.HandleRecordCompletion(st, cfg, os.Stdin)
}

func runGitHook(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: qoder-codecount git-hook <prepare-commit-msg|post-commit|post-rewrite|post-checkout>")
	}
	cfg, st, err := openClientEnv()
	if err != nil {
		return err
	}
	defer st.Close()

	wd, err := os.Getwd()
	if err != nil {
		return err
	}

	switch args[0] {
	case "post-checkout":
		if len(args) >= 4 && args[3] == "0" {
			return hook.HandleFileCheckout(st, wd)
		}
		return nil
	case "prepare-commit-msg":
		return hook.HandlePrepareCommitMsg(st, wd)
	case "post-commit":
		return hook.HandlePostCommit(st, cfg, wd)
	case "post-rewrite":
		reason := "rewrite"
		if len(args) >= 2 {
			reason = args[1]
		}
		return hook.HandlePostRewrite(st, cfg, wd, reason, os.Stdin)
	default:
		return nil
	}
}

func runFlush(args []string) error {
	fs := flag.NewFlagSet("flush", flag.ExitOnError)
	retryFailed := fs.Bool("retry-failed", false, "Re-queue permanently failed uploads before flushing")
	_ = fs.Parse(args)

	cfg, st, err := openClientEnv()
	if err != nil {
		return err
	}
	defer st.Close()
	if *retryFailed {
		if n, err := st.RetryFailedUploads(); err == nil && n > 0 {
			fmt.Printf("Re-queued %d failed uploads.\n", n)
		}
	}
	sent, failed, err := uploader.Flush(st, cfg)
	if err != nil {
		return err
	}
	if sent > 0 || failed > 0 {
		fmt.Printf("Flushed queue: sent=%d failed=%d\n", sent, failed)
	}
	return nil
}

func runStatus() error {
	cfg, st, err := openClientEnv()
	if err != nil {
		return err
	}
	defer st.Close()

	qCount, _ := st.QueueCount()
	fCount, _ := st.FailedQueueCount()
	sCount, _ := st.SnapshotCount()
	dbPath, _ := config.DBPath()
	hooksDir, _ := config.GitHooksDir()

	fmt.Printf("qoder-codecount %s\n", config.ClientVersion)
	fmt.Printf("  Server URL:         %s\n", cfg.ServerURL)
	fmt.Printf("  Employee ID:        %s\n", cfg.EmployeeID)
	fmt.Printf("  Similarity Thresh:  %.2f\n", cfg.SimilarityThreshold)
	fmt.Printf("  Local DB:           %s\n", dbPath)
	fmt.Printf("  Git Hooks Dir:      %s\n", hooksDir)
	fmt.Printf("  Buffered AI Lines:  %d\n", sCount)
	fmt.Printf("  Pending Uploads:    %d\n", qCount)
	if fCount > 0 {
		fmt.Printf("  Failed Uploads:     %d (run 'qoder-codecount flush --retry-failed' to retry)\n", fCount)
	}
	return nil
}

func runStats(args []string) error {
	fs := flag.NewFlagSet("stats", flag.ExitOnError)
	limit := fs.Int("limit", 15, "Number of recent commits to show")
	_ = fs.Parse(args)

	// Git reachability checks and queue updates belong to flush, not display.
	path, err := config.DBPath()
	if err != nil {
		return err
	}
	commits, err := store.ReadRecentStats(path, *limit)
	if err != nil {
		return err
	}
	if len(commits) == 0 {
		fmt.Println("No commits recorded locally yet.")
		return nil
	}

	fmt.Printf("%-10s %-22s %6s %8s %9s %8s %12s %8s %9s\n", "SHA", "REPO", "TOTAL", "AG_PURE", "AG_MOD", "TAB", "HUMAN/UNK", "AGENT_%", "HUM/UNK_%")
	for _, c := range commits {
		sha := c.CommitSHA
		if len(sha) > 8 {
			sha = sha[:8]
		}
		repo := c.RepoName
		if len(repo) > 22 {
			repo = repo[len(repo)-22:]
		}
		share := func(n int) string {
			if c.TotalAdded == 0 {
				return "-"
			}
			return fmt.Sprintf("%.1f%%", 100*float64(n)/float64(c.TotalAdded))
		}
		fmt.Printf("%-10s %-22s %6d %8d %9d %8d %12d %8s %9s\n",
			sha, repo, c.TotalAdded, c.AgentPureLines, c.AgentModifiedLines, c.CompletionPureLines+c.CompletionModLines, c.HumanPureLines,
			share(c.AgentPureLines+c.AgentModifiedLines), share(c.HumanPureLines))
	}
	return nil
}

func runInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	serverURL := fs.String("server", "", "Intranet qoder-codecount-server URL (e.g. http://codecount.internal:9090)")
	token := fs.String("token", "", "Optional API Bearer token")
	empID := fs.String("employee-id", "", "Optional employee ID")
	vsix := fs.String("vsix", "", "Optional path to Qoder CN IDE .vsix extension")
	dshPlugin := fs.String("dsh-plugin", "", "Optional path or package name for DeepSeek Harness (dsh) plugin")
	dshProfile := fs.String("dsh-profile", "", "Optional DeepSeek Harness profile name (default: all existing profiles)")
	skipGit := fs.Bool("skip-git", false, "Skip configuring global git core.hooksPath")
	skipQoder := fs.Bool("skip-qoder", false, "Skip configuring Qoder CN settings.json hooks")
	skipDSH := fs.Bool("skip-dsh", false, "Skip configuring DeepSeek Harness (dsh) plugin")
	_ = fs.Parse(args)

	return installer.Install(installer.InstallOptions{
		ServerURL:     *serverURL,
		APIToken:      *token,
		EmployeeID:    *empID,
		VSIXPath:      *vsix,
		DSHPluginPath: *dshPlugin,
		DSHProfile:    *dshProfile,
		SkipGit:       *skipGit,
		SkipQoder:     *skipQoder,
		SkipDSH:       *skipDSH,
	})
}

func runDSH(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: qoder-codecount dsh <install|uninstall|status> [flags]")
	}
	switch args[0] {
	case "install":
		fs := flag.NewFlagSet("dsh install", flag.ExitOnError)
		pluginPath := fs.String("plugin", "", "Path to dsh-plugin directory or npm package name")
		profile := fs.String("profile", "", "Optional DSH profile name under $DSH_HOME/profiles (default: all existing)")
		toolPrefix := fs.String("tool-prefix", "dsh:", "Prefix added to DSH tool names")
		debug := fs.Bool("debug", false, "Enable DSH plugin debug logging")
		_ = fs.Parse(args[1:])

		exePath, _ := os.Executable()
		if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
			exePath = resolved
		}
		p := strings.TrimSpace(*pluginPath)
		if p == "" {
			p = dsh.DiscoverPluginPath(exePath)
		}
		updated, err := dsh.Install(dsh.InstallOptions{
			PluginPath: p,
			CLIPath:    exePath,
			Profile:    *profile,
			ToolPrefix: *toolPrefix,
			Debug:      *debug,
		})
		if err != nil {
			return err
		}
		for _, patchPath := range updated {
			fmt.Printf("[OK] Configured DeepSeek Harness plugin in %s\n", patchPath)
		}
		return nil
	case "uninstall":
		removed, err := dsh.Uninstall()
		if err != nil {
			return err
		}
		if len(removed) == 0 {
			fmt.Println("[INFO] No managed DeepSeek Harness plugin entries found.")
			return nil
		}
		for _, patchPath := range removed {
			fmt.Printf("[OK] Removed DeepSeek Harness plugin from %s\n", patchPath)
		}
		return nil
	case "status":
		st, err := dsh.Inspect()
		if err != nil {
			return err
		}
		fmt.Printf("DSH Home: %s (exists=%v)\n", st.HomeDir, st.HomeFound)
		if len(st.Profiles) == 0 {
			fmt.Println("  No profiles found under profiles/")
			return nil
		}
		for _, p := range st.Profiles {
			state := "inactive"
			if p.Invalid {
				state = "invalid (run 'qoder-codecount dsh install')"
			} else if p.Managed {
				state = "active (managed)"
			} else if p.Active {
				state = "active (manual)"
			}
			fmt.Printf("  profile=%-16s %-16s %s\n", p.Name, state, p.PatchPath)
		}
		return nil
	default:
		return fmt.Errorf("unknown dsh subcommand %q (expected install, uninstall, or status)", args[0])
	}
}

func runDoctor() error {
	cfg, st, err := openClientEnv()
	if err != nil {
		return err
	}
	defer st.Close()

	fmt.Printf("=== qoder-codecount doctor (%s) ===\n", config.ClientVersion)

	// 1. Check Qoder settings.json files
	paths, _ := config.QoderSettingsPaths()
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			fmt.Printf("[WARN] Qoder settings missing: %s (run `qoder-codecount install`)\n", p)
			continue
		}
		s := string(b)
		hasHooks := strings.Contains(s, "PreToolUse") && strings.Contains(s, "PostToolUse") && strings.Contains(s, "Stop")
		if hasHooks {
			fmt.Printf("[OK]   Qoder hooks active in %s\n", p)
		} else {
			fmt.Printf("[WARN] Qoder hooks incomplete in %s (re-run `qoder-codecount install`)\n", p)
		}
	}

	// 2. Check IDE extension installation (local & Remote SSH)
	if home, err := os.UserHomeDir(); err == nil {
		extFound := false
		for _, base := range []string{".qoder", ".qoder-server", ".lingma", ".lingma-server"} {
			matches, _ := filepath.Glob(filepath.Join(home, base, "extensions", "*qoder-codecount-ide*"))
			for _, m := range matches {
				fmt.Printf("[OK]   IDE extension installed: %s\n", m)
				extFound = true
			}
		}
		if !extFound {
			fmt.Printf("[INFO] IDE .vsix extension not detected in ~/.qoder/extensions or ~/.qoder-server/extensions\n")
		}
	}

	// 2b. Check DeepSeek Harness (dsh) profiles if present on this machine
	if dshSt, err := dsh.Inspect(); err == nil && dshSt.HomeFound {
		for _, p := range dshSt.Profiles {
			if p.Invalid {
				fmt.Printf("[WARN] DeepSeek Harness profile patch is invalid YAML: %s (run `qoder-codecount dsh install` to repair)\n", p.PatchPath)
			} else if p.Active {
				fmt.Printf("[OK]   DeepSeek Harness plugin active in %s\n", p.PatchPath)
			} else {
				fmt.Printf("[INFO] DeepSeek Harness profile without plugin: %s (run `qoder-codecount dsh install`)\n", p.PatchPath)
			}
		}
	}

	// 3. Check Git core.hooksPath (including repo-local override check!)
	out, err := exec.Command("git", "config", "--show-origin", "--get-all", "core.hooksPath").Output()
	if err != nil || len(strings.TrimSpace(string(out))) == 0 {
		fmt.Printf("[WARN] git core.hooksPath is NOT set!\n")
	} else {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		for _, l := range lines {
			fmt.Printf("[OK]   git core.hooksPath -> %s\n", strings.TrimSpace(l))
		}
		if len(lines) > 1 {
			last := lines[len(lines)-1]
			if !strings.Contains(last, "qoder-codecount") {
				fmt.Printf("[WARN] Current repo overrides global core.hooksPath! Local hook will shadow qoder-codecount.\n")
			}
		}
	}

	// 4. Check server connectivity
	if cfg.ServerURL == "" {
		fmt.Printf("[WARN] ServerURL is empty in config.json\n")
	} else {
		client := &http.Client{Timeout: 3 * time.Second}
		resp, err := client.Get(strings.TrimRight(cfg.ServerURL, "/") + "/healthz")
		if err != nil {
			fmt.Printf("[WARN] Server unreachable (%s): %v\n", cfg.ServerURL, err)
		} else {
			_ = resp.Body.Close()
			fmt.Printf("[OK]   Server reachable (%s -> HTTP %d)\n", cfg.ServerURL, resp.StatusCode)
		}
	}

	// 5. Recent hook activity
	sCount, _ := st.SnapshotCount()
	qCount, _ := st.QueueCount()
	fmt.Printf("\nBuffered Uncommitted AI Lines: %d | Pending Uploads: %d\n", sCount, qCount)
	events, _ := st.RecentHookEvents(10)
	if len(events) == 0 {
		fmt.Println("Recent Hook Events: NONE YET (If Qoder IDE was already open during install, please restart Qoder IDE or check Settings -> Hooks)")
	} else {
		fmt.Println("Recent Hook Events (latest 10):")
		for _, e := range events {
			fmt.Printf("  %s  %-14s tool=%-16s +%d lines  %s\n",
				e.CreatedAt.Format("15:04:05"), e.EventType, e.ToolName, e.LinesAdded, e.Note)
		}
	}
	return nil
}

func printUsage() {
	fmt.Println(`qoder-codecount - AI Code Attribution Client for Qoder CN & Qoder CN CLI

Usage:
  qoder-codecount install --server <URL> [--token <TOKEN>] [--employee-id <ID>] [--vsix <PATH>] [--dsh-plugin <PATH>]
  qoder-codecount uninstall
  qoder-codecount dsh <install|uninstall|status>
  qoder-codecount doctor
  qoder-codecount status
  qoder-codecount stats [--limit 15]
  qoder-codecount flush
  qoder-codecount hook <prompt-submit|pre-tool|post-tool|stop>
  qoder-codecount record-completion
  qoder-codecount git-hook <prepare-commit-msg|post-commit|post-rewrite|post-checkout>
  qoder-codecount version`)
}

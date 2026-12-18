package config

import (
	"encoding/json"
	"os"
	"path/filepath"
)

const ClientVersion = "0.3.11"

// Config holds the local client configuration stored in ~/.qoder-codecount/config.json.
type Config struct {
	ServerURL                string  `json:"server_url"`
	APIToken                 string  `json:"api_token,omitempty"`
	EmployeeID               string  `json:"employee_id,omitempty"`
	SimilarityThreshold      float64 `json:"similarity_threshold"`
	IgnoreBlankLines         bool    `json:"ignore_blank_lines"`
	EnableGenerationTracking bool    `json:"enable_generation_tracking,omitempty"` // Optional diagnostic events for uncommitted writes.
	StrictShellOutputs       bool    `json:"strict_shell_outputs,omitempty"`       // Require output paths rather than inferring changes by time.
	// Retain old settings on upgrade; dedup now uses line evidence, not a file-wide timeout.
	AgentActiveWindowSec   int  `json:"agent_active_window_sec,omitempty"`
	AgentActiveWindowMs    int  `json:"agent_active_window_ms,omitempty"`
	EnableCrossCommitBlame bool `json:"enable_cross_commit_blame,omitempty"` // Opt-in: inherit AI lineage across separate commits via git blame (default false).
	DebugHookLog           bool `json:"debug_hook_log,omitempty"`
}

// DefaultConfig returns sensible defaults.
func DefaultConfig() Config {
	return Config{
		SimilarityThreshold: 0.50,
		IgnoreBlankLines:    true,
	}
}

// DataDir returns the client state directory (~/.qoder-codecount or $QODER_CODECOUNT_HOME).
func DataDir() (string, error) {
	if custom := os.Getenv("QODER_CODECOUNT_HOME"); custom != "" {
		return custom, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".qoder-codecount"), nil
}

// ConfigPath returns the path to config.json.
func ConfigPath() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// DBPath returns the path to local.db.
func DBPath() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "local.db"), nil
}

// GitHooksDir returns the global hooks directory managed by qoder-codecount.
func GitHooksDir() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "git-hooks"), nil
}

// QoderSettingsPaths returns all Qoder / Qoder CN settings.json paths to configure.
// Official Qoder IDE uses ~/.qoder/settings.json (or $QODER_CONFIG_DIR),
// Qoder CN CLI uses ~/.qoder-cn/settings.json (or $QODERCN_CONFIG_DIR),
// and older CN/Lingma builds may use ~/.lingma/settings.json.
// We unconditionally write both ~/.qoder/settings.json and ~/.qoder-cn/settings.json
// so Hooks work even if Qoder IDE is launched or connected via Remote SSH after installation.
func QoderSettingsPaths() ([]string, error) {
	seen := make(map[string]struct{})
	var paths []string
	add := func(p string) {
		p = filepath.Clean(p)
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			paths = append(paths, p)
		}
	}

	if custom := os.Getenv("QODER_CONFIG_DIR"); custom != "" {
		add(filepath.Join(custom, "settings.json"))
	}
	if custom := os.Getenv("QODERCN_CONFIG_DIR"); custom != "" {
		add(filepath.Join(custom, "settings.json"))
	}

	home, err := os.UserHomeDir()
	if err != nil {
		if len(paths) > 0 {
			return paths, nil
		}
		return nil, err
	}

	// Always configure both ~/.qoder/settings.json (Qoder IDE & standard CLI)
	// and ~/.qoder-cn/settings.json (Qoder CN CLI).
	add(filepath.Join(home, ".qoder", "settings.json"))
	add(filepath.Join(home, ".qoder-cn", "settings.json"))

	// Also configure ~/.lingma/settings.json if a Lingma directory exists on this machine.
	for _, dirName := range []string{".lingma", ".lingma-server"} {
		if st, err := os.Stat(filepath.Join(home, dirName)); err == nil && st.IsDir() {
			add(filepath.Join(home, ".lingma", "settings.json"))
			break
		}
	}
	return paths, nil
}

// Load reads config.json, falling back to defaults if the file doesn't exist yet.
func Load() (Config, error) {
	cfg := DefaultConfig()
	p, err := ConfigPath()
	if err != nil {
		return cfg, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			applyEnvOverrides(&cfg)
			return cfg, nil
		}
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return DefaultConfig(), err
	}
	if cfg.SimilarityThreshold <= 0 {
		cfg.SimilarityThreshold = 0.50
	}
	applyEnvOverrides(&cfg)
	return cfg, nil
}

func applyEnvOverrides(cfg *Config) {
	if v := os.Getenv("QODER_CODECOUNT_SERVER"); v != "" {
		cfg.ServerURL = v
	}
	if v := os.Getenv("QODER_CODECOUNT_TOKEN"); v != "" {
		cfg.APIToken = v
	}
	if cfg.EmployeeID == "" {
		if v := os.Getenv("QODER_EMPLOYEE_ID"); v != "" {
			cfg.EmployeeID = v
		} else if v := os.Getenv("EMPLOYEE_ID"); v != "" {
			cfg.EmployeeID = v
		}
	}
}

// Save writes config.json atomically.
func Save(cfg Config) error {
	p, err := ConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, append(data, '\n'), 0o600)
}

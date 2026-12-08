// Package config loads and validates the connection settings for both sides
// of the sync: an Actual Budget server (through its official Node API) and an
// OpenTodo server (through its REST API).
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config is the complete runtime configuration of one sync run.
type Config struct {
	// Actual Budget
	ActualServerURL      string
	ActualSyncID         string
	ActualAPIKey         string
	ActualPassword       string
	ActualBudgetPassword string
	ActualDataDir        string

	// OpenTodo
	OpenTodoURL       string
	OpenTodoToken     string
	OpenTodoProjectID string

	// Behaviour
	PaymentLabel string
	LookbackDays int
	// SyncInterval makes the process loop instead of exiting after one run.
	// Zero means "run once".
	SyncInterval time.Duration

	// Helper process
	NodePath      string
	HelperPath    string
	HelperTimeout time.Duration

	// EnvFile is the .env file that was loaded, if any.
	EnvFile string
}

// Load reads the optional .env file and then the process environment. Real
// environment variables always win over the file.
func Load(envFile string, requireAll bool) (*Config, error) {
	loaded, err := loadEnvFile(envFile)
	if err != nil {
		return nil, err
	}

	cfg := &Config{
		ActualServerURL:      stringVar("ACTUAL_SERVER_URL"),
		ActualSyncID:         stringVar("ACTUAL_SYNC_ID"),
		ActualAPIKey:         stringVar("ACTUAL_API_KEY"),
		ActualPassword:       stringVar("ACTUAL_PASSWORD"),
		ActualBudgetPassword: stringVar("ACTUAL_BUDGET_PASSWORD"),
		ActualDataDir:        stringVar("ACTUAL_DATA_DIR"),
		OpenTodoURL:          stringVar("OPENTODO_URL"),
		OpenTodoToken:        stringVar("OPENTODO_TOKEN"),
		OpenTodoProjectID:    stringVar("OPENTODO_PROJECT_ID"),
		PaymentLabel:         stringVarDefault("PAYMENT_LABEL", "payments"),
		NodePath:             stringVarDefault("NODE_PATH", "node"),
		HelperPath:           stringVar("ACTUAL_HELPER_PATH"),
		EnvFile:              loaded,
	}

	cfg.ActualServerURL = strings.TrimRight(strings.TrimSpace(cfg.ActualServerURL), "/")
	cfg.OpenTodoURL = strings.TrimRight(strings.TrimSpace(cfg.OpenTodoURL), "/")
	cfg.ActualSyncID = strings.TrimSpace(cfg.ActualSyncID)
	cfg.PaymentLabel = strings.TrimSpace(cfg.PaymentLabel)
	if cfg.PaymentLabel == "" {
		cfg.PaymentLabel = "payments"
	}

	cfg.LookbackDays = intVarDefault("ACTUAL_LOOKBACK_DAYS", 180)
	if cfg.LookbackDays < 1 {
		cfg.LookbackDays = 180
	}
	if raw := stringVar("SYNC_INTERVAL"); raw != "" {
		interval, err := time.ParseDuration(raw)
		if err != nil {
			return nil, fmt.Errorf("SYNC_INTERVAL %q is not a duration (use 15m, 1h or 90s)", raw)
		}
		cfg.SyncInterval = interval
	}
	cfg.HelperTimeout = time.Duration(intVarDefault("ACTUAL_HELPER_TIMEOUT_SECONDS", 180)) * time.Second

	resolvedDataDir, err := resolveDataDir(cfg.ActualDataDir)
	if err != nil {
		return nil, err
	}
	cfg.ActualDataDir = resolvedDataDir
	if cfg.HelperPath == "" {
		cfg.HelperPath = defaultHelperPath()
	}

	if requireAll {
		if err := cfg.Validate(); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

// Validate reports every missing or contradictory setting at once.
func (c *Config) Validate() error {
	var problems []string
	if c.ActualServerURL == "" {
		problems = append(problems, "ACTUAL_SERVER_URL is required (for example http://actual:5006)")
	}
	if c.ActualSyncID == "" {
		problems = append(problems, "ACTUAL_SYNC_ID is required (Actual: Settings -> Show advanced settings -> Sync ID)")
	}
	if c.ActualAPIKey == "" && c.ActualPassword == "" {
		problems = append(problems, "ACTUAL_API_KEY or ACTUAL_PASSWORD is required")
	}
	if c.ActualAPIKey != "" && c.ActualPassword != "" {
		problems = append(problems, "set only one of ACTUAL_API_KEY and ACTUAL_PASSWORD")
	}
	if c.OpenTodoURL == "" {
		problems = append(problems, "OPENTODO_URL is required (for example https://todo.example.com)")
	}
	if c.OpenTodoToken == "" {
		problems = append(problems, "OPENTODO_TOKEN is required (OpenTodo: Settings -> Integrations -> API tokens)")
	}
	if len(problems) > 0 {
		return fmt.Errorf("invalid configuration:\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

// Redacted returns a description of the configuration safe to log.
func (c *Config) Redacted() string {
	return fmt.Sprintf(
		"actual=%s syncId=%s auth=%s opentodo=%s label=%q project=%q helper=%s",
		c.ActualServerURL, shortID(c.ActualSyncID), c.actualAuthKind(),
		c.OpenTodoURL, c.PaymentLabel, valueOr(c.OpenTodoProjectID, "-"), c.HelperPath,
	)
}

func (c *Config) actualAuthKind() string {
	if c.ActualAPIKey != "" {
		return "api-key"
	}
	if c.ActualPassword != "" {
		return "password"
	}
	return "none"
}

func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8] + "..."
}

func valueOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// defaultHelperPath looks next to the executable first, then in the current
// directory, which covers both an installed binary and `go run ./...`.
func defaultHelperPath() string {
	candidates := []string{}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "helper", "actual-api.mjs"),
			filepath.Join(dir, "..", "helper", "actual-api.mjs"),
		)
	}
	candidates = append(candidates, filepath.Join("helper", "actual-api.mjs"))
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			abs, err := filepath.Abs(c)
			if err == nil {
				return abs
			}
			return c
		}
	}
	return filepath.Join("helper", "actual-api.mjs")
}

func stringVar(name string) string {
	return strings.TrimSpace(os.Getenv(name))
}

func stringVarDefault(name, fallback string) string {
	if v := stringVar(name); v != "" {
		return v
	}
	return fallback
}

func intVarDefault(name string, fallback int) int {
	v := stringVar(name)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

// resolveDataDir picks a writable directory for the Actual budget cache. An
// explicit ACTUAL_DATA_DIR is validated immediately so a bad path fails with a
// clear message instead of a Node EPERM deep inside the helper.
func resolveDataDir(explicit string) (string, error) {
	if explicit != "" {
		if err := ensureWritableDir(explicit); err != nil {
			return "", fmt.Errorf("ACTUAL_DATA_DIR %q is not writable: %w", explicit, err)
		}
		return explicit, nil
	}

	var candidates []string
	if cacheDir, err := os.UserCacheDir(); err == nil {
		candidates = append(candidates, filepath.Join(cacheDir, "actual-opentodo-sync", "actual"))
	}
	candidates = append(candidates, filepath.Join(os.TempDir(), "actual-opentodo-sync", "actual"))
	if cwd, err := os.Getwd(); err == nil {
		// Last resort for locked-down Windows accounts, containers without a
		// writable home, and sandboxes that only allow the working directory.
		candidates = append(candidates, filepath.Join(cwd, ".actual-cache"))
	}

	var problems []string
	for _, dir := range candidates {
		if err := ensureWritableDir(dir); err == nil {
			return dir, nil
		} else {
			problems = append(problems, fmt.Sprintf("%s (%v)", dir, err))
		}
	}
	return "", fmt.Errorf(
		"no writable directory for the Actual budget cache; set ACTUAL_DATA_DIR to a writable path (tried %s)",
		strings.Join(problems, ", "),
	)
}

// ensureWritableDir creates dir and proves it accepts writes.
func ensureWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".write-test-*")
	if err != nil {
		return err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Remove(name)
}

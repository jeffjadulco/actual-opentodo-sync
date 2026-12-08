package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseEnvLine(t *testing.T) {
	tests := []struct {
		line      string
		wantKey   string
		wantValue string
		wantOK    bool
		wantErr   bool
	}{
		{line: "KEY=value", wantKey: "KEY", wantValue: "value", wantOK: true},
		{line: "  KEY = value  ", wantKey: "KEY", wantValue: "value", wantOK: true},
		{line: "export KEY=value", wantKey: "KEY", wantValue: "value", wantOK: true},
		{line: `KEY="a value"`, wantKey: "KEY", wantValue: "a value", wantOK: true},
		{line: `KEY='a value'`, wantKey: "KEY", wantValue: "a value", wantOK: true},
		{line: "KEY=value # trailing comment", wantKey: "KEY", wantValue: "value", wantOK: true},
		{line: "KEY=abc#123", wantKey: "KEY", wantValue: "abc#123", wantOK: true},
		{line: "# comment only"},
		{line: ""},
		{line: "NO_EQUALS", wantErr: true},
		{line: "=value", wantErr: true},
	}
	for _, tc := range tests {
		key, value, ok, err := parseEnvLine(tc.line)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseEnvLine(%q) expected an error", tc.line)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseEnvLine(%q) error: %v", tc.line, err)
			continue
		}
		if ok != tc.wantOK || key != tc.wantKey || value != tc.wantValue {
			t.Errorf("parseEnvLine(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.line, key, value, ok, tc.wantKey, tc.wantValue, tc.wantOK)
		}
	}
}

func TestLoadEnvFileDoesNotOverrideEnvironment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := "AT_TEST_FROM_FILE=file\nAT_TEST_PRESET=from-file\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AT_TEST_PRESET", "from-env")
	os.Unsetenv("AT_TEST_FROM_FILE")
	t.Cleanup(func() { os.Unsetenv("AT_TEST_FROM_FILE") })

	loaded, err := loadEnvFile(path)
	if err != nil {
		t.Fatalf("loadEnvFile: %v", err)
	}
	if loaded != path {
		t.Errorf("loaded path = %q, want %q", loaded, path)
	}
	if got := os.Getenv("AT_TEST_FROM_FILE"); got != "file" {
		t.Errorf("AT_TEST_FROM_FILE = %q, want file", got)
	}
	if got := os.Getenv("AT_TEST_PRESET"); got != "from-env" {
		t.Errorf("AT_TEST_PRESET = %q, environment must win", got)
	}
}

func TestValidateReportsAllProblems(t *testing.T) {
	cfg := &Config{}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("empty config should be invalid")
	}
	for _, want := range []string{"ACTUAL_SERVER_URL", "ACTUAL_SYNC_ID", "ACTUAL_API_KEY", "OPENTODO_URL", "OPENTODO_TOKEN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

func TestLoadSyncInterval(t *testing.T) {
	t.Setenv("ACTUAL_SERVER_URL", "http://actual:5006")
	t.Setenv("ACTUAL_SYNC_ID", "sync-id")
	t.Setenv("ACTUAL_API_KEY", "key")
	t.Setenv("OPENTODO_URL", "https://todo.example.com")
	t.Setenv("OPENTODO_TOKEN", "token")
	t.Setenv("SYNC_INTERVAL", "15m")
	t.Setenv("ACTUAL_DATA_DIR", t.TempDir())

	cfg, err := Load("", true)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SyncInterval != 15*time.Minute {
		t.Fatalf("SyncInterval = %s, want 15m", cfg.SyncInterval)
	}

	t.Setenv("SYNC_INTERVAL", "not-a-duration")
	if _, err := Load("", true); err == nil || !strings.Contains(err.Error(), "SYNC_INTERVAL") {
		t.Fatalf("Load with a bad interval = %v, want a SYNC_INTERVAL error", err)
	}
}

func TestResolveDataDirFallsBackToWorkingDirectory(t *testing.T) {
	work := t.TempDir()
	blocked := filepath.Join(work, "blocked")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Make every standard cache location unusable: a file where a directory is
	// expected makes MkdirAll fail on every platform.
	t.Setenv("LocalAppData", blocked)
	t.Setenv("XDG_CACHE_HOME", blocked)
	t.Setenv("TMPDIR", blocked)
	t.Setenv("TMP", blocked)
	t.Setenv("TEMP", blocked)
	t.Chdir(work)

	dir, err := resolveDataDir("")
	if err != nil {
		t.Fatalf("resolveDataDir: %v", err)
	}
	want := filepath.Join(work, ".actual-cache")
	if dir != want {
		t.Fatalf("resolveDataDir = %q, want %q", dir, want)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("fallback directory was not created: %v", err)
	}
}

func TestLoadRejectsMissingExplicitEnvFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing.env"), false); err == nil {
		t.Fatal("an explicit missing env file should be an error")
	}
}

func TestLoadRejectsBothActualCredentials(t *testing.T) {
	t.Setenv("ACTUAL_SERVER_URL", "http://actual:5006")
	t.Setenv("ACTUAL_SYNC_ID", "sync-id")
	t.Setenv("ACTUAL_API_KEY", "key")
	t.Setenv("ACTUAL_PASSWORD", "password")
	t.Setenv("OPENTODO_URL", "https://todo.example.com")
	t.Setenv("OPENTODO_TOKEN", "token")
	t.Setenv("ACTUAL_DATA_DIR", t.TempDir())

	if _, err := Load("", true); err == nil || !strings.Contains(err.Error(), "only one of") {
		t.Fatalf("Load should reject both credentials, got %v", err)
	}
}

func TestLoadRejectsUnwritableDataDir(t *testing.T) {
	t.Setenv("ACTUAL_SERVER_URL", "http://actual:5006")
	t.Setenv("ACTUAL_SYNC_ID", "sync-id")
	t.Setenv("ACTUAL_API_KEY", "key")
	t.Setenv("OPENTODO_URL", "https://todo.example.com")
	t.Setenv("OPENTODO_TOKEN", "token")

	// A regular file cannot be used as the cache directory.
	path := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACTUAL_DATA_DIR", path)

	if _, err := Load("", true); err == nil || !strings.Contains(err.Error(), "ACTUAL_DATA_DIR") {
		t.Fatalf("Load with an unwritable ACTUAL_DATA_DIR = %v, want a clear error", err)
	}
}

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfigMissingReturnsDefaults(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join(t.TempDir(), "nonexistent.yaml"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Server.Port != ":8105" {
		t.Fatalf("expected default port :8105, got %s", cfg.Server.Port)
	}
	if cfg.Convert.RefDocMaxBytes != 524288 {
		t.Fatalf("expected default 524288, got %d", cfg.Convert.RefDocMaxBytes)
	}
	if cfg.VLM.IsConfigured() {
		t.Fatalf("empty VLM should not be configured")
	}
	if cfg.Storage.AssetRetentionDays != 365 {
		t.Fatal("默认原件保留期应为 365 天")
	}
	if cfg.Storage.RetentionDays != 30 {
		t.Fatalf("expected default retention_days 30, got %d", cfg.Storage.RetentionDays)
	}
	if cfg.Storage.EffectiveDataDir() != "./data" {
		t.Fatalf("expected default data_dir ./data, got %s", cfg.Storage.EffectiveDataDir())
	}
	if cfg.Storage.MaxJobsPerUser != 100 || cfg.Storage.MaxStorageMBPerUser != 500 {
		t.Fatalf("unexpected per-user quota defaults: %+v", cfg.Storage)
	}
	if cfg.Storage.MaxRunningJobs != 10 || cfg.Storage.MaxRunningPerUser != 3 {
		t.Fatalf("unexpected running concurrency defaults: %+v", cfg.Storage)
	}
}

func TestLoadConfigParsesValuesAndNormalizesPort(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `
server:
  port: "9105"
  max_upload_mb: 25
vlm:
  base_url: "http://127.0.0.1:8088/v1"
  api_key: "sk-test"
  model: "qwen2.5-vl"
  max_concurrency: 5
convert:
  strip_cover: true
database:
  host: "10.0.0.2"
  port: 5433
  user: "markdocx_user"
  password: "secret"
  dbname: "code_shield"
auth:
  jwt_secret: "shared-secret"
  standalone_mode: true
storage:
  data_dir: "/var/lib/markdocx"
  retention_days: 45
  asset_retention_days: 180
  max_jobs_per_user: 200
  max_storage_mb_per_user: 1024
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg.Server.Port != ":9105" {
		t.Fatalf("expected :9105, got %s", cfg.Server.Port)
	}
	if cfg.Server.MaxUploadMB != 25 {
		t.Fatalf("expected max_upload_mb 25, got %d", cfg.Server.MaxUploadMB)
	}
	if !cfg.VLM.IsConfigured() {
		t.Fatalf("expected VLM to be configured")
	}
	if cfg.VLM.MaxConcurrency != 5 {
		t.Fatalf("expected max_concurrency 5, got %d", cfg.VLM.MaxConcurrency)
	}
	if !cfg.Convert.StripCover {
		t.Fatalf("expected strip_cover true")
	}
	if !cfg.Convert.StripTOC {
		t.Fatalf("expected strip_toc default true")
	}
	if cfg.Database.Host != "10.0.0.2" || cfg.Database.Port != 5433 || cfg.Database.DBName != "code_shield" {
		t.Fatalf("unexpected database config: %+v", cfg.Database)
	}
	if cfg.Auth.JWTSecret != "shared-secret" || !cfg.Auth.StandaloneMode {
		t.Fatalf("unexpected auth config: %+v", cfg.Auth)
	}
	if cfg.Storage.EffectiveDataDir() != "/var/lib/markdocx" || cfg.Storage.RetentionDays != 45 || cfg.Storage.AssetRetentionDays != 180 {
		t.Fatalf("unexpected storage config: %+v", cfg.Storage)
	}
	if cfg.Storage.MaxJobsPerUser != 200 || cfg.Storage.MaxStorageMBPerUser != 1024 {
		t.Fatalf("unexpected storage quota config: %+v", cfg.Storage)
	}
}

func TestLegacyTempDirFallsBackToDataDir(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `
storage:
  temp_dir: "/legacy/tmp_jobs"
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg.Storage.EffectiveDataDir() != "/legacy/tmp_jobs" {
		t.Fatalf("expected fallback to legacy temp_dir, got %s", cfg.Storage.EffectiveDataDir())
	}
	if cfg.Storage.AssetRetentionDays != 365 {
		t.Fatal("默认原件保留期应为 365 天")
	}
	if cfg.Storage.RetentionDays != 30 {
		t.Fatalf("expected retention_days default 30, got %d", cfg.Storage.RetentionDays)
	}
}

func TestVLMPlaceholderKeyNotConfigured(t *testing.T) {
	cfg := DefaultConfig()
	cfg.VLM.BaseURL = "https://api.openai.com/v1"
	cfg.VLM.Model = "gpt-4o"
	cfg.VLM.APIKey = "YOUR_VLM_API_KEY"
	if cfg.VLM.IsConfigured() {
		t.Fatalf("placeholder API key must report IsConfigured=false")
	}
}

func TestLoadConfigStrictMissingErrors(t *testing.T) {
	if _, err := LoadConfigStrict(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatalf("expected error from LoadConfigStrict for missing file")
	}
}

func TestMermaidValidatorConfigDefaultsAndExplicitZero(t *testing.T) {
	def := DefaultConfig()
	if def.Convert.MermaidValidator != "auto" || def.Convert.MermaidMaxRepairs != 2 {
		t.Fatalf("unexpected mermaid defaults: validator=%q max_repairs=%d", def.Convert.MermaidValidator, def.Convert.MermaidMaxRepairs)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `
convert:
  mermaid_validator: "go"
  mermaid_validator_dir: "/opt/mermaid-validator"
  mermaid_max_repairs: 0
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Convert.MermaidValidator != "go" || cfg.Convert.MermaidValidatorDir != "/opt/mermaid-validator" || cfg.Convert.MermaidMaxRepairs != 0 {
		t.Fatalf("expected explicit zero and go mode preserved, got %+v", cfg.Convert)
	}
}

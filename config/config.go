package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	commonModels "code-common/backend/models"

	"gopkg.in/yaml.v3"
)

const (
	ModuleKey   = "markdocx"
	ServiceName = "Code-Markdocx"
	AdminRole   = "markdocx_admin"
	TablePrefix = "markdocx_"
)

var AppVersion = "dev"

type ServerConfig struct {
	Port              string        `yaml:"port"`
	GinLog            bool          `yaml:"gin_log"`
	ReadTimeout       time.Duration `yaml:"read_timeout"`
	ReadHeaderTimeout time.Duration `yaml:"read_header_timeout"`
	WriteTimeout      time.Duration `yaml:"write_timeout"`
	IdleTimeout       time.Duration `yaml:"idle_timeout"`
	MaxHeaderBytes    int           `yaml:"max_header_bytes"`
	MaxUploadMB       int64         `yaml:"max_upload_mb"`
}

type VLMConfig struct {
	BaseURL              string  `yaml:"base_url"`
	APIKey               string  `yaml:"api_key"`
	Model                string  `yaml:"model"`
	TimeoutSeconds       int     `yaml:"timeout_seconds"`
	MaxConcurrency       int     `yaml:"max_concurrency"`
	GlobalMaxConcurrency int     `yaml:"global_max_concurrency"`
	MaxRetries           int     `yaml:"max_retries"`
	Temperature          float64 `yaml:"temperature"`
	MaxTokens            int     `yaml:"max_tokens"`
	UserAgent            string  `yaml:"user_agent"`
	ExtraSystemPrompt    string  `yaml:"extra_system_prompt"`
	CacheDir             string  `yaml:"cache_dir"`
}

// IsConfigured reports whether static VLM settings are usable for API calls.
func (v VLMConfig) IsConfigured() bool {
	base := strings.TrimSpace(v.BaseURL)
	model := strings.TrimSpace(v.Model)
	key := strings.TrimSpace(v.APIKey)
	if base == "" || model == "" {
		return false
	}
	if strings.EqualFold(key, "YOUR_VLM_API_KEY") {
		return false
	}
	return true
}

func (v VLMConfig) EffectiveUserAgent() string {
	if ua := strings.TrimSpace(v.UserAgent); ua != "" {
		return ua
	}
	ver := strings.TrimSpace(AppVersion)
	if ver == "" {
		ver = "dev"
	}
	return "Code-Markdocx/" + ver
}

type AssetsConfig struct {
	Naming     string `yaml:"naming"`      // hash | sequence (CLI default hash; Web stays sequence)
	KeepPolicy string `yaml:"keep_policy"` // auto | all | none
}

type ConvertConfig struct {
	StripTOC            bool         `yaml:"strip_toc"`
	StripCover          bool         `yaml:"strip_cover"`
	StripRevisionTable  bool         `yaml:"strip_revision_table"`
	MinImagePx          int          `yaml:"min_image_px"`
	MaxImageDim         int          `yaml:"max_image_dim"`
	DedupeLogoThreshold int          `yaml:"dedupe_logo_threshold"`
	SofficePath         string       `yaml:"soffice_path"`
	RefDocMaxBytes      int64        `yaml:"ref_doc_max_bytes"`
	Assets              AssetsConfig `yaml:"assets"`
	Redact              bool         `yaml:"redact"`
	GlossaryFile        string       `yaml:"glossary_file"`
	ZipMaxFiles         int          `yaml:"zip_max_files"`
	ZipMaxSingleEntryMB int          `yaml:"zip_max_single_entry_mb"`
	ZipMaxTotalMB       int          `yaml:"zip_max_total_mb"`
	MermaidValidator    string       `yaml:"mermaid_validator"`     // auto | node | go
	MermaidValidatorDir string       `yaml:"mermaid_validator_dir"` // optional dir containing node_modules/mermaid
	MermaidMaxRepairs   int          `yaml:"mermaid_max_repairs"`   // max automatic VLM RepairImage attempts (default 2, 0 disables)
}

type BatchConfig struct {
	Workers      int    `yaml:"workers"`
	FailOnVerify bool   `yaml:"fail_on_verify"`
	StateFile    string `yaml:"state_file"`
	Report       string `yaml:"report"`
}

type XLSXConfig struct {
	Enabled    bool   `yaml:"enabled"`
	MaxRows    int    `yaml:"max_rows"`
	MaxCols    int    `yaml:"max_cols"`
	MergeStyle string `yaml:"merge_style"` // top_left | fill | fill_marked
}

type FrontmatterConfig struct {
	TemplateFile string `yaml:"template_file"`
}

type VerifyConfig struct {
	RulesFile string `yaml:"rules_file"`
	FailOn    string `yaml:"fail_on"` // error | warn
}

const DefaultAssetRetentionDays = 365

type StorageConfig struct {
	AssetRetentionDays  int    `yaml:"asset_retention_days"`
	DataDir             string `yaml:"data_dir"`
	RetentionDays       int    `yaml:"retention_days"`
	ReapIntervalMinutes int    `yaml:"reap_interval_minutes"`
	MaxRunningJobs      int    `yaml:"max_running_jobs"`
	MaxRunningPerUser   int    `yaml:"max_running_per_user"`
	MaxJobsPerUser      int    `yaml:"max_jobs_per_user"`
	MaxStorageMBPerUser int64  `yaml:"max_storage_mb_per_user"`

	// Legacy fields preserved for backward-compatible config parsing.
	TempDir       string `yaml:"temp_dir"`
	JobTTLMinutes int    `yaml:"job_ttl_minutes"`
	MaxActiveJobs int    `yaml:"max_active_jobs"`
}

// EffectiveDataDir returns the configured persistent directory with fallback to legacy temp_dir.
func (s StorageConfig) EffectiveDataDir() string {
	if d := strings.TrimSpace(s.DataDir); d != "" {
		return d
	}
	if d := strings.TrimSpace(s.TempDir); d != "" {
		return d
	}
	return "./data"
}

// EffectiveRetentionDays returns the retention period in days (default 30).
func (s StorageConfig) EffectiveRetentionDays() int {
	if s.RetentionDays > 0 {
		return s.RetentionDays
	}
	return 30
}

type Config struct {
	Server      ServerConfig                `yaml:"server"`
	Database    commonModels.DatabaseConfig `yaml:"database"`
	Auth        commonModels.AuthConfig     `yaml:"auth"`
	VLM         VLMConfig                   `yaml:"vlm"`
	Convert     ConvertConfig               `yaml:"convert"`
	Batch       BatchConfig                 `yaml:"batch"`
	XLSX        XLSXConfig                  `yaml:"xlsx"`
	Frontmatter FrontmatterConfig           `yaml:"frontmatter"`
	Verify      VerifyConfig                `yaml:"verify"`
	Storage     StorageConfig               `yaml:"storage"`
}

func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Port:              ":8105",
			GinLog:            true,
			ReadTimeout:       120 * time.Second,
			ReadHeaderTimeout: 10 * time.Second,
			WriteTimeout:      180 * time.Second,
			IdleTimeout:       180 * time.Second,
			MaxHeaderBytes:    1048576,
			MaxUploadMB:       50,
		},
		Database: commonModels.DatabaseConfig{
			Host:         "127.0.0.1",
			Port:         5432,
			User:         "postgres",
			DBName:       "code_shield",
			SSLMode:      "disable",
			MaxOpenConns: 50,
			MaxIdleConns: 10,
		},
		VLM: VLMConfig{
			TimeoutSeconds: 90,
			MaxConcurrency: 3,
			MaxRetries:     2,
			Temperature:    0.1,
			MaxTokens:      4096,
		},
		Convert: ConvertConfig{
			StripTOC:            true,
			StripCover:          false,
			StripRevisionTable:  true,
			MinImagePx:          48,
			MaxImageDim:         2048,
			DedupeLogoThreshold: 3,
			RefDocMaxBytes:      524288,
			Assets: AssetsConfig{
				Naming:     "hash",
				KeepPolicy: "auto",
			},
			ZipMaxFiles:         2000,
			ZipMaxSingleEntryMB: 50,
			ZipMaxTotalMB:       200,
			MermaidValidator:    "auto",
			MermaidMaxRepairs:   2,
		},
		Batch: BatchConfig{
			Workers:      2,
			FailOnVerify: true,
			StateFile:    "batch-state.json",
			Report:       "batch-report.csv",
		},
		XLSX: XLSXConfig{
			Enabled:    true,
			MaxRows:    2000,
			MaxCols:    40,
			MergeStyle: "top_left",
		},
		Verify: VerifyConfig{
			FailOn: "error",
		},
		Storage: StorageConfig{
			AssetRetentionDays:  DefaultAssetRetentionDays,
			DataDir:             "./data",
			RetentionDays:       30,
			ReapIntervalMinutes: 60,
			MaxRunningJobs:      10,
			MaxRunningPerUser:   3,
			MaxJobsPerUser:      100,
			MaxStorageMBPerUser: 500,
		},
	}
}

func LoadConfig(path string) (*Config, error) {
	return loadConfig(path, false)
}

// LoadConfigStrict behaves like LoadConfig except it returns an error if the config file does not exist.
func LoadConfigStrict(path string) (*Config, error) {
	return loadConfig(path, true)
}

func loadConfig(path string, strict bool) (*Config, error) {
	cfg := DefaultConfig()
	if strings.TrimSpace(path) == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !strict {
			return cfg, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	// Reset default DataDir before unmarshal so legacy temp_dir fallback works when data_dir is omitted.
	cfg.Storage.DataDir = ""
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	applyDefaults(cfg)
	return cfg, nil
}

func applyDefaults(cfg *Config) {
	def := DefaultConfig()
	if strings.TrimSpace(cfg.Server.Port) == "" {
		cfg.Server.Port = def.Server.Port
	}
	if !strings.HasPrefix(cfg.Server.Port, ":") {
		cfg.Server.Port = ":" + cfg.Server.Port
	}
	if cfg.Server.ReadTimeout <= 0 {
		cfg.Server.ReadTimeout = def.Server.ReadTimeout
	}
	if cfg.Server.ReadHeaderTimeout <= 0 {
		cfg.Server.ReadHeaderTimeout = def.Server.ReadHeaderTimeout
	}
	if cfg.Server.WriteTimeout <= 0 {
		cfg.Server.WriteTimeout = def.Server.WriteTimeout
	}
	if cfg.Server.IdleTimeout <= 0 {
		cfg.Server.IdleTimeout = def.Server.IdleTimeout
	}
	if cfg.Server.MaxHeaderBytes <= 0 {
		cfg.Server.MaxHeaderBytes = def.Server.MaxHeaderBytes
	}
	if cfg.Server.MaxUploadMB <= 0 {
		cfg.Server.MaxUploadMB = def.Server.MaxUploadMB
	}

	if strings.TrimSpace(cfg.Database.Host) == "" {
		cfg.Database.Host = def.Database.Host
	}
	if cfg.Database.Port <= 0 {
		cfg.Database.Port = def.Database.Port
	}
	if strings.TrimSpace(cfg.Database.User) == "" {
		cfg.Database.User = def.Database.User
	}
	if strings.TrimSpace(cfg.Database.DBName) == "" {
		cfg.Database.DBName = def.Database.DBName
	}
	if strings.TrimSpace(cfg.Database.SSLMode) == "" {
		cfg.Database.SSLMode = def.Database.SSLMode
	}
	if cfg.Database.MaxOpenConns <= 0 {
		cfg.Database.MaxOpenConns = def.Database.MaxOpenConns
	}
	if cfg.Database.MaxIdleConns <= 0 {
		cfg.Database.MaxIdleConns = def.Database.MaxIdleConns
	}

	if cfg.VLM.TimeoutSeconds <= 0 {
		cfg.VLM.TimeoutSeconds = def.VLM.TimeoutSeconds
	}
	if cfg.VLM.MaxConcurrency <= 0 {
		cfg.VLM.MaxConcurrency = def.VLM.MaxConcurrency
	}
	if cfg.VLM.MaxRetries < 0 {
		cfg.VLM.MaxRetries = def.VLM.MaxRetries
	}
	if cfg.VLM.MaxTokens <= 0 {
		cfg.VLM.MaxTokens = def.VLM.MaxTokens
	}

	if cfg.Convert.MinImagePx <= 0 {
		cfg.Convert.MinImagePx = def.Convert.MinImagePx
	}
	if cfg.Convert.MaxImageDim <= 0 {
		cfg.Convert.MaxImageDim = def.Convert.MaxImageDim
	}
	if cfg.Convert.DedupeLogoThreshold <= 0 {
		cfg.Convert.DedupeLogoThreshold = def.Convert.DedupeLogoThreshold
	}
	if cfg.Convert.RefDocMaxBytes <= 0 {
		cfg.Convert.RefDocMaxBytes = def.Convert.RefDocMaxBytes
	}
	if strings.TrimSpace(cfg.Convert.Assets.Naming) == "" {
		cfg.Convert.Assets.Naming = def.Convert.Assets.Naming
	}
	if strings.TrimSpace(cfg.Convert.Assets.KeepPolicy) == "" {
		cfg.Convert.Assets.KeepPolicy = def.Convert.Assets.KeepPolicy
	}
	if cfg.Convert.ZipMaxFiles <= 0 {
		cfg.Convert.ZipMaxFiles = def.Convert.ZipMaxFiles
	}
	if cfg.Convert.ZipMaxSingleEntryMB <= 0 {
		cfg.Convert.ZipMaxSingleEntryMB = def.Convert.ZipMaxSingleEntryMB
	}
	if cfg.Convert.ZipMaxTotalMB <= 0 {
		cfg.Convert.ZipMaxTotalMB = def.Convert.ZipMaxTotalMB
	}
	if strings.TrimSpace(cfg.Convert.MermaidValidator) == "" {
		cfg.Convert.MermaidValidator = def.Convert.MermaidValidator
	}
	if cfg.Convert.MermaidMaxRepairs < 0 {
		cfg.Convert.MermaidMaxRepairs = 0
	}
	if cfg.Batch.Workers <= 0 {
		cfg.Batch.Workers = def.Batch.Workers
	}
	if strings.TrimSpace(cfg.Batch.StateFile) == "" {
		cfg.Batch.StateFile = def.Batch.StateFile
	}
	if strings.TrimSpace(cfg.Batch.Report) == "" {
		cfg.Batch.Report = def.Batch.Report
	}
	if cfg.XLSX.MaxRows <= 0 {
		cfg.XLSX.MaxRows = def.XLSX.MaxRows
	}
	if cfg.XLSX.MaxCols <= 0 {
		cfg.XLSX.MaxCols = def.XLSX.MaxCols
	}
	if strings.TrimSpace(cfg.XLSX.MergeStyle) == "" {
		cfg.XLSX.MergeStyle = def.XLSX.MergeStyle
	}
	if strings.TrimSpace(cfg.Verify.FailOn) == "" {
		cfg.Verify.FailOn = def.Verify.FailOn
	}

	if strings.TrimSpace(cfg.Storage.DataDir) == "" {
		if strings.TrimSpace(cfg.Storage.TempDir) != "" {
			cfg.Storage.DataDir = strings.TrimSpace(cfg.Storage.TempDir)
		} else {
			cfg.Storage.DataDir = def.Storage.DataDir
		}
	}
	if cfg.Storage.AssetRetentionDays <= 0 {
		cfg.Storage.AssetRetentionDays = DefaultAssetRetentionDays
	}
	if cfg.Storage.RetentionDays <= 0 {
		cfg.Storage.RetentionDays = def.Storage.RetentionDays
	}
	if cfg.Storage.ReapIntervalMinutes <= 0 {
		cfg.Storage.ReapIntervalMinutes = def.Storage.ReapIntervalMinutes
	}
	if cfg.Storage.MaxRunningJobs <= 0 {
		cfg.Storage.MaxRunningJobs = def.Storage.MaxRunningJobs
	}
	if cfg.Storage.MaxRunningPerUser <= 0 {
		cfg.Storage.MaxRunningPerUser = def.Storage.MaxRunningPerUser
	}
	if cfg.Storage.MaxJobsPerUser <= 0 {
		cfg.Storage.MaxJobsPerUser = def.Storage.MaxJobsPerUser
	}
	if cfg.Storage.MaxStorageMBPerUser <= 0 {
		cfg.Storage.MaxStorageMBPerUser = def.Storage.MaxStorageMBPerUser
	}
}

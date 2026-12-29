package server

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"code-markdocx/config"
	"code-markdocx/models"
	"code-markdocx/pkg/docxparser"
	"code-markdocx/pkg/mdpolish"
	"code-markdocx/pkg/vlm"

	"gorm.io/gorm"
)

var (
	ErrJobNotFound            = errors.New("job not found")
	ErrImageNotFound          = errors.New("image not found")
	ErrTooManyJobs            = errors.New("当前服务端并发转译任务已满，请稍后再试")
	ErrTooManyUserRunningJobs = errors.New("您当前正在进行的转译任务已达并发上限，请等待完成后再试")
	ErrUserQuotaExceeded      = errors.New("您的历史文档数量已达配额上限，请先清理部分历史文档")
	ErrStorageQuotaExceeded   = errors.New("您的历史文档存储空间已达配额上限，请先清理部分历史文档")
	ErrJobRunning             = errors.New("job is still running")
	ErrLayoutPolishInProgress = errors.New("layout polish already in progress")
	ErrNoLayoutSnapshot       = errors.New("no layout polish snapshot to revert")
)

const (
	docIRFilename            = "doc_ir.json.gz"
	docBeforePolishFilename  = "doc_before_polish.json.gz"
	interruptedErrorMessage  = "服务重启或停机导致后台转译中断，请重新上传文档或手动重试单图"
	defaultRetentionDays     = 30
	defaultReapIntervalMins  = 60
	defaultMaxRunningJobs    = 10
	defaultMaxRunningPerUser = 3
	defaultMaxJobsPerUser    = 100
	defaultMaxStorageMBUser  = int64(500)
)

type JobStatus string

const (
	JobRunning JobStatus = "running"
	JobDone    JobStatus = "done"
	JobFailed  JobStatus = "failed"
)

type JobOptions struct {
	StripTOC                 bool `json:"strip_toc"`
	StripCover               bool `json:"strip_cover"`
	StripRevisionTable       bool `json:"strip_revision_table"`
	SkipVLM                  bool `json:"skip_vlm"`
	KeepUnconvertedOriginals bool `json:"keep_unconverted_originals"`
	AILayoutPolish           bool `json:"ai_layout_polish"`
}

type BundleAsset struct {
	ArchivePath string
	DiskPath    string
}

type ImageFileMeta struct {
	Digest      string
	Path        string
	ContentType string
}

type Job struct {
	ID                     string
	OwnerUserID            uint
	OwnerName              string
	OwnerEmail             string
	Filename               string
	FileSize               int64
	Operator               string
	GlossaryHints          string
	Options                JobOptions
	Status                 JobStatus
	Error                  string
	CreatedAt              time.Time
	UpdatedAt              time.Time
	ExpiresAt              time.Time
	WorkDir                string
	Doc                    *docxparser.DocumentIR
	DocBeforeLayoutPolish  *docxparser.DocumentIR
	FormatStats            mdpolish.FormatStats
	LayoutPolished         bool
	LayoutPolishing        bool
	LayoutPolishAppliedOps int
	LayoutPolishSummary    string
	HasLayoutSnapshot      bool
	ImageOrder             []string
	Images                 map[string]*mdpolish.ImageState
	ImageFiles             map[string]ImageFileMeta
	Markdown               string
	Preflight              mdpolish.PreflightReport
	StorageBytes           int64
	ProgressDone           int
	ProgressTotal          int
	Cancel                 context.CancelFunc `json:"-"`
}

type JobSummary struct {
	ID            string                `json:"id"`
	DocumentID    string                `json:"document_id,omitempty"`
	Filename      string                `json:"filename"`
	Status        JobStatus             `json:"status"`
	CreatedAt     time.Time             `json:"created_at"`
	ExpiresAt     time.Time             `json:"expires_at"`
	ProgressDone  int                   `json:"progress_done"`
	ProgressTotal int                   `json:"progress_total"`
	ImageCount    int                   `json:"image_count"`
	ByteSize      int                   `json:"byte_size"`
	StorageBytes  int64                 `json:"storage_bytes"`
	NoiseStats    docxparser.NoiseStats `json:"noise_stats"`
}

type JobDetail struct {
	ID                     string                   `json:"id"`
	DocumentID             string                   `json:"document_id,omitempty"`
	Filename               string                   `json:"filename"`
	OwnerName              string                   `json:"owner_name,omitempty"`
	GlossaryHints          string                   `json:"glossary_hints"`
	Options                JobOptions               `json:"options"`
	Status                 JobStatus                `json:"status"`
	Error                  string                   `json:"error,omitempty"`
	CreatedAt              time.Time                `json:"created_at"`
	UpdatedAt              time.Time                `json:"updated_at"`
	ExpiresAt              time.Time                `json:"expires_at"`
	ProgressDone           int                      `json:"progress_done"`
	ProgressTotal          int                      `json:"progress_total"`
	NoiseStats             docxparser.NoiseStats    `json:"noise_stats"`
	FormatStats            mdpolish.FormatStats     `json:"format_stats"`
	LayoutPolished         bool                     `json:"layout_polished"`
	LayoutPolishAppliedOps int                      `json:"layout_polish_applied_ops"`
	LayoutPolishSummary    string                   `json:"layout_polish_summary,omitempty"`
	StorageBytes           int64                    `json:"storage_bytes"`
	Images                 []*mdpolish.ImageState   `json:"images"`
	Markdown               string                   `json:"markdown"`
	Preflight              mdpolish.PreflightReport `json:"preflight"`
}

type StoreOptions struct {
	AssetRetentionDays  int
	DataDir             string
	RetentionDays       int
	ReapIntervalMinutes int
	MaxRunningJobs      int
	MaxRunningPerUser   int
	MaxJobsPerUser      int
	MaxStorageMBPerUser int64
	RefDocMaxBytes      int64
}

type ListJobsQuery struct {
	Page     int
	PageSize int
	Keyword  string
	Status   string
}

type UserQuotaInfo struct {
	UsedJobs      int   `json:"used_jobs"`
	MaxJobs       int   `json:"max_jobs"`
	UsedBytes     int64 `json:"used_bytes"`
	MaxBytes      int64 `json:"max_bytes"`
	RetentionDays int   `json:"retention_days"`
}

type JobListResult struct {
	Jobs     []JobSummary  `json:"jobs"`
	Total    int64         `json:"total"`
	Page     int           `json:"page"`
	PageSize int           `json:"page_size"`
	Quota    UserQuotaInfo `json:"quota"`
}

type JobStore struct {
	assetRetentionDays  int
	library             [256]libraryShard
	conversions         sync.WaitGroup
	db                  *gorm.DB
	dataDir             string
	retentionDays       int
	reapInterval        time.Duration
	maxRunningJobs      int
	maxRunningPerUser   int
	maxJobsPerUser      int
	maxStorageBytesUser int64
	refDocMaxBytes      int64

	createMu        sync.Mutex
	stateMu         sync.Mutex
	jobLocks        map[string]*sync.Mutex
	cancels         map[string]context.CancelFunc
	layoutPolishing map[string]bool

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

func NewJobStore(db *gorm.DB, opts StoreOptions) (*JobStore, error) {
	if db == nil {
		return nil, fmt.Errorf("database handle is required")
	}
	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		dataDir = "./data"
	}
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data dir %s: %w", dataDir, err)
	}
	jobsRoot := filepath.Join(absDataDir, "jobs")
	if err := os.MkdirAll(jobsRoot, 0750); err != nil {
		return nil, fmt.Errorf("create jobs root dir %s: %w", jobsRoot, err)
	}

	retentionDays := opts.RetentionDays
	if retentionDays <= 0 {
		retentionDays = defaultRetentionDays
	}
	reapMins := opts.ReapIntervalMinutes
	if reapMins <= 0 {
		reapMins = defaultReapIntervalMins
	}
	maxRunning := opts.MaxRunningJobs
	if maxRunning <= 0 {
		maxRunning = defaultMaxRunningJobs
	}
	maxRunningUser := opts.MaxRunningPerUser
	if maxRunningUser <= 0 {
		maxRunningUser = defaultMaxRunningPerUser
	}
	maxJobsUser := opts.MaxJobsPerUser
	if maxJobsUser <= 0 {
		maxJobsUser = defaultMaxJobsPerUser
	}
	maxStorageMB := opts.MaxStorageMBPerUser
	if maxStorageMB <= 0 {
		maxStorageMB = defaultMaxStorageMBUser
	}
	refDocMaxBytes := opts.RefDocMaxBytes
	if refDocMaxBytes <= 0 {
		refDocMaxBytes = 524288
	}

	if opts.AssetRetentionDays <= 0 {
		opts.AssetRetentionDays = config.DefaultAssetRetentionDays
	}
	js := &JobStore{
		assetRetentionDays:  opts.AssetRetentionDays,
		db:                  db,
		dataDir:             absDataDir,
		retentionDays:       retentionDays,
		reapInterval:        time.Duration(reapMins) * time.Minute,
		maxRunningJobs:      maxRunning,
		maxRunningPerUser:   maxRunningUser,
		maxJobsPerUser:      maxJobsUser,
		maxStorageBytesUser: maxStorageMB * 1024 * 1024,
		refDocMaxBytes:      refDocMaxBytes,
		jobLocks:            make(map[string]*sync.Mutex),
		cancels:             make(map[string]context.CancelFunc),
		layoutPolishing:     make(map[string]bool),
		stopCh:              make(chan struct{}),
	}

	if recovered, err := js.RecoverInterruptedJobs(); err != nil {
		return nil, fmt.Errorf("recover interrupted running jobs: %w", err)
	} else if recovered > 0 {
		log.Printf("[code-markdocx] 启动自愈: 已将 %d 个因上次进程中断残留的运行中任务标记为失败", recovered)
	}

	js.wg.Add(1)
	go js.reapLoop()
	return js, nil
}

func (s *JobStore) jobsRootDir() string {
	return filepath.Join(s.dataDir, "jobs")
}

func validateJobID(jobID string) error {
	clean := strings.TrimSpace(jobID)
	if clean == "" || clean == "." || clean == ".." {
		return fmt.Errorf("invalid job id")
	}
	if strings.ContainsAny(clean, `/\`) || strings.Contains(clean, "..") {
		return fmt.Errorf("invalid job id: path separator not allowed")
	}
	return nil
}

func (s *JobStore) jobDir(jobID string) (string, error) {
	if err := validateJobID(jobID); err != nil {
		return "", err
	}
	dir := filepath.Join(s.jobsRootDir(), jobID)
	cleanRoot := filepath.Clean(s.jobsRootDir()) + string(filepath.Separator)
	cleanDir := filepath.Clean(dir)
	if !strings.HasPrefix(cleanDir, cleanRoot) {
		return "", fmt.Errorf("job dir escapes root")
	}
	return cleanDir, nil
}

func (s *JobStore) resolveSafeJobPath(jobID, relPath string) (string, error) {
	jDir, err := s.jobDir(jobID)
	if err != nil {
		return "", err
	}
	cleanRel := filepath.Clean(filepath.FromSlash(strings.TrimSpace(relPath)))
	if cleanRel == "" || cleanRel == "." || filepath.IsAbs(cleanRel) || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe relative path %q", relPath)
	}
	fullPath := filepath.Clean(filepath.Join(jDir, cleanRel))
	if !strings.HasPrefix(fullPath, jDir+string(filepath.Separator)) {
		return "", fmt.Errorf("relative path escapes job dir")
	}
	return fullPath, nil
}

func (s *JobStore) jobMutex(jobID string) *sync.Mutex {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	mu, ok := s.jobLocks[jobID]
	if !ok {
		mu = &sync.Mutex{}
		s.jobLocks[jobID] = mu
	}
	return mu
}

func (s *JobStore) registerCancel(jobID string, cancel context.CancelFunc) {
	if cancel == nil {
		return
	}
	s.stateMu.Lock()
	s.cancels[jobID] = cancel
	s.stateMu.Unlock()
}

func (s *JobStore) unregisterCancel(jobID string) context.CancelFunc {
	s.stateMu.Lock()
	cancel := s.cancels[jobID]
	delete(s.cancels, jobID)
	s.stateMu.Unlock()
	return cancel
}

func (s *JobStore) CreateJobDir(jobID string) (string, error) {
	dir, err := s.jobDir(jobID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0750); err != nil {
		return "", err
	}
	return dir, nil
}

func (s *JobStore) RecoverInterruptedJobs() (int64, error) {
	now := time.Now()
	if err := s.db.Model(&models.MarkdocxConversion{}).Where("status = ?", JobRunning).Updates(map[string]any{"status": JobFailed, "finished_at": now}).Error; err != nil {
		return 0, err
	}
	res := s.db.Model(&models.MarkdocxJob{}).
		Where("status = ?", string(JobRunning)).
		Updates(map[string]any{
			"status":     string(JobFailed),
			"error":      interruptedErrorMessage,
			"updated_at": now,
		})
	return res.RowsAffected, res.Error
}

func (s *JobStore) AddJob(job *Job) error { return s.addJob(job, nil) }

func (s *JobStore) addJob(job *Job, reg *registration) error {
	if job == nil {
		return fmt.Errorf("job is nil")
	}
	if err := validateJobID(job.ID); err != nil {
		return err
	}
	jDir, err := s.jobDir(job.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(jDir, 0750); err != nil {
		return fmt.Errorf("ensure job dir: %w", err)
	}

	// 在锁外准备序列化与磁盘大文件写入
	s.reassembleJob(job)

	docIRPath := filepath.Join(jDir, docIRFilename)
	var docIRSize int64
	if job.Doc != nil {
		sz, err := writeGzipJSONAtomic(docIRPath, job.Doc)
		if err != nil {
			return fmt.Errorf("persist doc_ir: %w", err)
		}
		docIRSize = sz
	}

	var beforePolishSize int64
	if job.DocBeforeLayoutPolish != nil {
		bpPath := filepath.Join(jDir, docBeforePolishFilename)
		sz, err := writeGzipJSONAtomic(bpPath, job.DocBeforeLayoutPolish)
		if err != nil {
			return fmt.Errorf("persist doc_before_polish: %w", err)
		}
		beforePolishSize = sz
		job.HasLayoutSnapshot = true
	}

	// 计算相对路径与磁盘存储体积
	totalStorageBytes := docIRSize + beforePolishSize + int64(len(job.Markdown))
	imgRows := make([]models.MarkdocxJobImage, 0, len(job.ImageOrder))
	for idx, imgID := range job.ImageOrder {
		st := job.Images[imgID]
		if st == nil {
			continue
		}
		stateJSON := mustMarshalJSON(st)
		relPath := ""
		ct := ""
		var fileSize int64
		if meta, ok := job.ImageFiles[imgID]; ok && strings.TrimSpace(meta.Path) != "" {
			rel, relErr := filepath.Rel(jDir, meta.Path)
			if relErr != nil {
				return fmt.Errorf("compute relative path for %s: %w", imgID, relErr)
			}
			if _, safeErr := s.resolveSafeJobPath(job.ID, rel); safeErr != nil {
				return fmt.Errorf("invalid image file path for %s: %w", imgID, safeErr)
			}
			relPath = filepath.ToSlash(rel)
			ct = meta.ContentType
			if info, statErr := os.Stat(meta.Path); statErr == nil {
				fileSize = info.Size()
				totalStorageBytes += fileSize
			}
		}
		imgRows = append(imgRows, models.MarkdocxJobImage{
			JobID:       job.ID,
			ImageID:     imgID,
			SeqOrder:    idx,
			StateJSON:   stateJSON,
			RelPath:     relPath,
			ContentType: ct,
			FileSize:    fileSize,
		})
	}
	job.StorageBytes = totalStorageBytes

	var noiseStats docxparser.NoiseStats
	if job.Doc != nil {
		noiseStats = job.Doc.NoiseStats
	}

	s.createMu.Lock()
	defer s.createMu.Unlock()

	now := time.Now()
	if job.Status == JobRunning {
		if reg == nil || reg.mode != "joined" {
			var active, legacy int64
			if err := s.db.Model(&models.MarkdocxConversion{}).Where("status = ?", JobRunning).Count(&active).Error; err != nil {
				return err
			}
			if err := s.db.Model(&models.MarkdocxJob{}).Where("status = ? AND conversion_id = ''", JobRunning).Count(&legacy).Error; err != nil {
				return err
			}
			if int(active+legacy) >= s.maxRunningJobs {
				return ErrTooManyJobs
			}
		}
		var userRunning int64
		if err := s.db.Model(&models.MarkdocxJob{}).
			Where("owner_user_id = ? AND status = ?", job.OwnerUserID, string(JobRunning)).
			Count(&userRunning).Error; err != nil {
			return err
		}
		if int(userRunning) >= s.maxRunningPerUser {
			return ErrTooManyUserRunningJobs
		}
	}

	var userJobCount int64
	if err := s.db.Model(&models.MarkdocxJob{}).
		Where("owner_user_id = ?", job.OwnerUserID).
		Count(&userJobCount).Error; err != nil {
		return err
	}
	if int(userJobCount) >= s.maxJobsPerUser {
		return ErrUserQuotaExceeded
	}

	var userStorageBytes int64
	if err := s.db.Model(&models.MarkdocxJob{}).
		Where("owner_user_id = ?", job.OwnerUserID).
		Select("COALESCE(SUM(storage_bytes), 0)").
		Scan(&userStorageBytes).Error; err != nil {
		return err
	}
	if userStorageBytes+totalStorageBytes > s.maxStorageBytesUser {
		return ErrStorageQuotaExceeded
	}

	job.CreatedAt = now
	job.UpdatedAt = now
	job.ExpiresAt = now.AddDate(0, 0, s.retentionDays)

	jobRow := models.MarkdocxJob{
		ID:                     job.ID,
		OwnerUserID:            job.OwnerUserID,
		OwnerName:              truncateStr(job.OwnerName, 128),
		OwnerEmail:             truncateStr(job.OwnerEmail, 192),
		Filename:               truncateStr(job.Filename, 255),
		FileSize:               job.FileSize,
		GlossaryHints:          job.GlossaryHints,
		OptionsJSON:            mustMarshalJSON(job.Options),
		Status:                 string(job.Status),
		Error:                  job.Error,
		ProgressDone:           job.ProgressDone,
		ProgressTotal:          job.ProgressTotal,
		NoiseStatsJSON:         mustMarshalJSON(noiseStats),
		FormatStatsJSON:        mustMarshalJSON(job.FormatStats),
		LayoutPolished:         job.LayoutPolished,
		LayoutPolishAppliedOps: job.LayoutPolishAppliedOps,
		LayoutPolishSummary:    job.LayoutPolishSummary,
		HasLayoutSnapshot:      job.HasLayoutSnapshot,
		Markdown:               job.Markdown,
		PreflightJSON:          mustMarshalJSON(job.Preflight),
		ImageCount:             len(imgRows),
		ByteSize:               len(job.Markdown),
		StorageBytes:           totalStorageBytes,
		ExpiresAt:              job.ExpiresAt,
		CreatedAt:              job.CreatedAt,
		UpdatedAt:              job.UpdatedAt,
	}

	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if reg != nil {
			if err := reg.save(tx, &jobRow); err != nil {
				return err
			}
		}
		if err := tx.Create(&jobRow).Error; err != nil {
			return err
		}
		if len(imgRows) > 0 {
			if err := tx.Create(&imgRows).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if job.Status == JobRunning && job.Cancel != nil {
		s.registerCancel(job.ID, job.Cancel)
	}
	return nil
}

func (s *JobStore) GetDetail(ownerUserID uint, id string) (*JobDetail, error) {
	var row models.MarkdocxJob
	if err := s.db.Where("id = ? AND owner_user_id = ?", id, ownerUserID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrJobNotFound
		}
		return nil, err
	}

	var imgRows []models.MarkdocxJobImage
	if err := s.db.Where("job_id = ?", id).Order("seq_order ASC").Find(&imgRows).Error; err != nil {
		return nil, err
	}

	return s.rowToDetail(&row, imgRows), nil
}

func (s *JobStore) ListJobs(ownerUserID uint, q ListJobsQuery) (*JobListResult, error) {
	page := q.Page
	if page <= 0 {
		page = 1
	}
	pageSize := q.PageSize
	if pageSize <= 0 {
		pageSize = 25
	}
	if pageSize > 100 {
		pageSize = 100
	}

	baseQuery := s.db.Model(&models.MarkdocxJob{}).Where("owner_user_id = ?", ownerUserID)
	if kw := strings.TrimSpace(q.Keyword); kw != "" {
		baseQuery = baseQuery.Where("filename ILIKE ?", "%"+kw+"%")
	}
	if st := strings.TrimSpace(q.Status); st != "" && st != "all" {
		baseQuery = baseQuery.Where("status = ?", st)
	}

	var total int64
	if err := baseQuery.Count(&total).Error; err != nil {
		return nil, err
	}

	var rows []models.MarkdocxJob
	if err := baseQuery.
		Select("id, document_id, filename, status, created_at, expires_at, progress_done, progress_total, image_count, byte_size, storage_bytes, noise_stats_json").
		Order("created_at DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&rows).Error; err != nil {
		return nil, err
	}

	summaries := make([]JobSummary, 0, len(rows))
	for _, r := range rows {
		var ns docxparser.NoiseStats
		if err := json.Unmarshal([]byte(r.NoiseStatsJSON), &ns); err != nil {
			log.Printf("[code-markdocx] 解析 NoiseStatsJSON 失败(job=%s): %v", r.ID, err)
		}
		summaries = append(summaries, JobSummary{
			ID:            r.ID,
			DocumentID:    r.DocumentID,
			Filename:      r.Filename,
			Status:        JobStatus(r.Status),
			CreatedAt:     r.CreatedAt,
			ExpiresAt:     r.ExpiresAt,
			ProgressDone:  r.ProgressDone,
			ProgressTotal: r.ProgressTotal,
			ImageCount:    r.ImageCount,
			ByteSize:      r.ByteSize,
			StorageBytes:  r.StorageBytes,
			NoiseStats:    ns,
		})
	}

	var usedJobs int64
	if err := s.db.Model(&models.MarkdocxJob{}).
		Where("owner_user_id = ?", ownerUserID).
		Count(&usedJobs).Error; err != nil {
		return nil, err
	}
	var usedBytes int64
	if err := s.db.Model(&models.MarkdocxJob{}).
		Where("owner_user_id = ?", ownerUserID).
		Select("COALESCE(SUM(storage_bytes), 0)").
		Scan(&usedBytes).Error; err != nil {
		return nil, err
	}

	return &JobListResult{
		Jobs:     summaries,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
		Quota: UserQuotaInfo{
			UsedJobs:      int(usedJobs),
			MaxJobs:       s.maxJobsPerUser,
			UsedBytes:     usedBytes,
			MaxBytes:      s.maxStorageBytesUser,
			RetentionDays: s.retentionDays,
		},
	}, nil
}

func (s *JobStore) DeleteJob(ownerUserID uint, id string) error {
	mu := s.jobMutex(id)
	mu.Lock()
	defer mu.Unlock()

	var row models.MarkdocxJob
	if err := s.db.Select("id").Where("id = ? AND owner_user_id = ?", id, ownerUserID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrJobNotFound
		}
		return err
	}

	if cancel := s.unregisterCancel(id); cancel != nil {
		cancel()
	}

	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("job_id = ?", id).Delete(&models.MarkdocxJobImage{}).Error; err != nil {
			return err
		}
		if err := tx.Where("id = ? AND owner_user_id = ?", id, ownerUserID).Delete(&models.MarkdocxJob{}).Error; err != nil {
			return err
		}
		return nil
	}); err != nil {
		return err
	}

	if dir, err := s.jobDir(id); err == nil {
		removeResource(dir)
	}
	return nil
}

func (s *JobStore) ExtendRetention(ownerUserID uint, id string, days int) (time.Time, error) {
	if days <= 0 {
		days = s.retentionDays
	}
	mu := s.jobMutex(id)
	mu.Lock()
	defer mu.Unlock()

	now := time.Now()
	newExpires := now.AddDate(0, 0, days)
	res := s.db.Model(&models.MarkdocxJob{}).
		Where("id = ? AND owner_user_id = ?", id, ownerUserID).
		Updates(map[string]any{
			"expires_at": newExpires,
			"updated_at": now,
		})
	if res.Error != nil {
		return time.Time{}, res.Error
	}
	if res.RowsAffected == 0 {
		return time.Time{}, ErrJobNotFound
	}
	return newExpires, nil
}

func (s *JobStore) GetImageFile(ownerUserID uint, jobID, imgID string) (ImageFileMeta, error) {
	var count int64
	if err := s.db.Model(&models.MarkdocxJob{}).
		Where("id = ? AND owner_user_id = ?", jobID, ownerUserID).
		Count(&count).Error; err != nil {
		return ImageFileMeta{}, err
	}
	if count == 0 {
		return ImageFileMeta{}, ErrJobNotFound
	}

	var imgRow models.MarkdocxJobImage
	if err := s.db.Where("job_id = ? AND image_id = ?", jobID, imgID).First(&imgRow).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ImageFileMeta{}, ErrImageNotFound
		}
		return ImageFileMeta{}, err
	}
	if strings.TrimSpace(imgRow.RelPath) == "" {
		return ImageFileMeta{}, ErrImageNotFound
	}

	fullPath, err := s.resolveSafeJobPath(jobID, imgRow.RelPath)
	if err != nil {
		return ImageFileMeta{}, ErrImageNotFound
	}
	return ImageFileMeta{
		Path:        fullPath,
		ContentType: imgRow.ContentType,
	}, nil
}

func (s *JobStore) UpdateImage(ownerUserID uint, jobID, imgID string, fn func(st *mdpolish.ImageState)) (*mdpolish.ImageState, string, mdpolish.PreflightReport, error) {
	mu := s.jobMutex(jobID)
	mu.Lock()
	defer mu.Unlock()

	job, imgRows, err := s.loadFullJobForOwnerLocked(ownerUserID, jobID, true)
	if err != nil {
		return nil, "", mdpolish.PreflightReport{}, err
	}
	st, ok := job.Images[imgID]
	if !ok {
		return nil, "", mdpolish.PreflightReport{}, ErrImageNotFound
	}

	fn(st)
	job.UpdatedAt = time.Now()
	s.reassembleJob(job)

	newStateJSON := mustMarshalJSON(st)
	storageBytes := s.recomputeStorageBytes(job, imgRows)

	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.MarkdocxJobImage{}).
			Where("job_id = ? AND image_id = ?", jobID, imgID).
			Update("state_json", newStateJSON).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.MarkdocxJob{}).
			Where("id = ? AND owner_user_id = ?", jobID, ownerUserID).
			Updates(map[string]any{
				"markdown":       job.Markdown,
				"preflight_json": mustMarshalJSON(job.Preflight),
				"byte_size":      len(job.Markdown),
				"storage_bytes":  storageBytes,
				"updated_at":     job.UpdatedAt,
			}).Error; err != nil {
			return err
		}
		return nil
	}); err != nil {
		return nil, "", mdpolish.PreflightReport{}, err
	}

	copied := *st
	return &copied, job.Markdown, job.Preflight, nil
}

func (s *JobStore) UpdateImagesBatch(ownerUserID uint, jobID string, fn func(job *Job) int) ([]*mdpolish.ImageState, string, mdpolish.PreflightReport, int, error) {
	mu := s.jobMutex(jobID)
	mu.Lock()
	defer mu.Unlock()

	job, imgRows, err := s.loadFullJobForOwnerLocked(ownerUserID, jobID, true)
	if err != nil {
		return nil, "", mdpolish.PreflightReport{}, 0, err
	}
	updated := fn(job)
	job.UpdatedAt = time.Now()
	s.reassembleJob(job)
	storageBytes := s.recomputeStorageBytes(job, imgRows)

	if err := s.db.Transaction(func(tx *gorm.DB) error {
		for _, id := range job.ImageOrder {
			if st := job.Images[id]; st != nil {
				if err := tx.Model(&models.MarkdocxJobImage{}).
					Where("job_id = ? AND image_id = ?", jobID, id).
					Update("state_json", mustMarshalJSON(st)).Error; err != nil {
					return err
				}
			}
		}
		return tx.Model(&models.MarkdocxJob{}).
			Where("id = ? AND owner_user_id = ?", jobID, ownerUserID).
			Updates(map[string]any{
				"markdown":       job.Markdown,
				"preflight_json": mustMarshalJSON(job.Preflight),
				"byte_size":      len(job.Markdown),
				"storage_bytes":  storageBytes,
				"updated_at":     job.UpdatedAt,
			}).Error
	}); err != nil {
		return nil, "", mdpolish.PreflightReport{}, 0, err
	}

	imgs := make([]*mdpolish.ImageState, 0, len(job.ImageOrder))
	for _, id := range job.ImageOrder {
		if st := job.Images[id]; st != nil {
			cp := *st
			imgs = append(imgs, &cp)
		}
	}
	return imgs, job.Markdown, job.Preflight, updated, nil
}

// MutateJobSystem 供后台异步转译 worker 更新运行中任务进度与结果。
func (s *JobStore) MutateJobSystem(jobID string, mutateDoc bool, fn func(job *Job)) error {
	mu := s.jobMutex(jobID)
	mu.Lock()
	defer mu.Unlock()

	job, imgRows, err := s.loadFullJobSystemLocked(jobID, true)
	if err != nil {
		return err
	}

	fn(job)
	job.UpdatedAt = time.Now()
	s.reassembleJob(job)

	if mutateDoc && job.Doc != nil {
		jDir, dirErr := s.jobDir(jobID)
		if dirErr != nil {
			return dirErr
		}
		if _, writeErr := writeGzipJSONAtomic(filepath.Join(jDir, docIRFilename), job.Doc); writeErr != nil {
			return writeErr
		}
	}
	if job.DocBeforeLayoutPolish != nil {
		jDir, dirErr := s.jobDir(jobID)
		if dirErr != nil {
			return dirErr
		}
		if _, writeErr := writeGzipJSONAtomic(filepath.Join(jDir, docBeforePolishFilename), job.DocBeforeLayoutPolish); writeErr != nil {
			return writeErr
		}
		job.HasLayoutSnapshot = true
	}

	storageBytes := s.recomputeStorageBytes(job, imgRows)
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		for _, id := range job.ImageOrder {
			if st := job.Images[id]; st != nil {
				if err := tx.Model(&models.MarkdocxJobImage{}).
					Where("job_id = ? AND image_id = ?", jobID, id).
					Update("state_json", mustMarshalJSON(st)).Error; err != nil {
					return err
				}
			}
		}
		return tx.Model(&models.MarkdocxJob{}).
			Where("id = ?", jobID).
			Updates(map[string]any{
				"status":                    string(job.Status),
				"error":                     job.Error,
				"progress_done":             job.ProgressDone,
				"progress_total":            job.ProgressTotal,
				"layout_polished":           job.LayoutPolished,
				"layout_polish_applied_ops": job.LayoutPolishAppliedOps,
				"layout_polish_summary":     job.LayoutPolishSummary,
				"has_layout_snapshot":       job.HasLayoutSnapshot,
				"markdown":                  job.Markdown,
				"preflight_json":            mustMarshalJSON(job.Preflight),
				"byte_size":                 len(job.Markdown),
				"storage_bytes":             storageBytes,
				"updated_at":                job.UpdatedAt,
			}).Error
	}); err != nil {
		return err
	}

	if job.Status != JobRunning {
		s.unregisterCancel(jobID)
	}
	return nil
}

// BeginLayoutPolish 校验任务归属与互斥标志，并返回隔离的 DocumentIR 深拷贝供外部 LLM 调用。
func (s *JobStore) BeginLayoutPolish(ownerUserID uint, jobID string) (*docxparser.DocumentIR, string, error) {
	var row models.MarkdocxJob
	if err := s.db.Where("id = ? AND owner_user_id = ?", jobID, ownerUserID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, "", ErrJobNotFound
		}
		return nil, "", err
	}
	if JobStatus(row.Status) == JobRunning {
		return nil, "", ErrJobRunning
	}

	s.stateMu.Lock()
	if s.layoutPolishing[jobID] {
		s.stateMu.Unlock()
		return nil, "", ErrLayoutPolishInProgress
	}
	s.layoutPolishing[jobID] = true
	s.stateMu.Unlock()

	jDir, err := s.jobDir(jobID)
	if err != nil {
		s.CancelLayoutPolishFlag(jobID)
		return nil, "", err
	}
	doc, err := loadDocIRFromDisk(filepath.Join(jDir, docIRFilename))
	if err != nil {
		s.CancelLayoutPolishFlag(jobID)
		return nil, "", err
	}
	return mdpolish.CloneDocumentIR(doc), row.GlossaryHints, nil
}

func (s *JobStore) CancelLayoutPolishFlag(jobID string) {
	s.stateMu.Lock()
	delete(s.layoutPolishing, jobID)
	s.stateMu.Unlock()
}

func (s *JobStore) FinishLayoutPolish(
	ownerUserID uint,
	jobID string,
	ops []vlm.LayoutPolishOp,
	summary string,
) (markdown string, preflight mdpolish.PreflightReport, applied int, totalApplied int, polished bool, finalSummary string, err error) {
	defer s.CancelLayoutPolishFlag(jobID)

	mu := s.jobMutex(jobID)
	mu.Lock()
	defer mu.Unlock()

	job, imgRows, loadErr := s.loadFullJobForOwnerLocked(ownerUserID, jobID, true)
	if loadErr != nil {
		return "", mdpolish.PreflightReport{}, 0, 0, false, "", loadErr
	}

	jDir, dirErr := s.jobDir(jobID)
	if dirErr != nil {
		return "", mdpolish.PreflightReport{}, 0, 0, false, "", dirErr
	}

	if len(ops) > 0 && job.Doc != nil {
		var snapshot *docxparser.DocumentIR
		if !job.HasLayoutSnapshot {
			snapshot = mdpolish.CloneDocumentIR(job.Doc)
		}
		applied = mdpolish.ApplyLayoutPolishOps(job.Doc, ops)
		if applied > 0 {
			if !job.HasLayoutSnapshot && snapshot != nil {
				if _, wErr := writeGzipJSONAtomic(filepath.Join(jDir, docBeforePolishFilename), snapshot); wErr != nil {
					return "", mdpolish.PreflightReport{}, 0, 0, false, "", wErr
				}
				job.HasLayoutSnapshot = true
			}
			if _, wErr := writeGzipJSONAtomic(filepath.Join(jDir, docIRFilename), job.Doc); wErr != nil {
				return "", mdpolish.PreflightReport{}, 0, 0, false, "", wErr
			}
			job.LayoutPolished = true
			job.LayoutPolishAppliedOps += applied
			job.LayoutPolishSummary = summary
			job.UpdatedAt = time.Now()
			s.reassembleJob(job)
		}
	}

	if applied == 0 && !job.LayoutPolished {
		if summary != "" {
			job.LayoutPolishSummary = summary
		} else {
			job.LayoutPolishSummary = "文档结构已较为清晰，未发现需要调整的排版项"
		}
	}

	storageBytes := s.recomputeStorageBytes(job, imgRows)
	if err := s.db.Model(&models.MarkdocxJob{}).
		Where("id = ? AND owner_user_id = ?", jobID, ownerUserID).
		Updates(map[string]any{
			"layout_polished":           job.LayoutPolished,
			"layout_polish_applied_ops": job.LayoutPolishAppliedOps,
			"layout_polish_summary":     job.LayoutPolishSummary,
			"has_layout_snapshot":       job.HasLayoutSnapshot,
			"markdown":                  job.Markdown,
			"preflight_json":            mustMarshalJSON(job.Preflight),
			"byte_size":                 len(job.Markdown),
			"storage_bytes":             storageBytes,
			"updated_at":                time.Now(),
		}).Error; err != nil {
		return "", mdpolish.PreflightReport{}, 0, 0, false, "", err
	}

	return job.Markdown, job.Preflight, applied, job.LayoutPolishAppliedOps, job.LayoutPolished, job.LayoutPolishSummary, nil
}

func (s *JobStore) RevertLayoutPolish(ownerUserID uint, jobID string) (string, mdpolish.PreflightReport, error) {
	mu := s.jobMutex(jobID)
	mu.Lock()
	defer mu.Unlock()

	s.stateMu.Lock()
	polishing := s.layoutPolishing[jobID]
	s.stateMu.Unlock()
	if polishing {
		return "", mdpolish.PreflightReport{}, ErrLayoutPolishInProgress
	}

	job, imgRows, err := s.loadFullJobForOwnerLocked(ownerUserID, jobID, false)
	if err != nil {
		return "", mdpolish.PreflightReport{}, err
	}
	if job.Status == JobRunning {
		return "", mdpolish.PreflightReport{}, ErrJobRunning
	}

	jDir, err := s.jobDir(jobID)
	if err != nil {
		return "", mdpolish.PreflightReport{}, err
	}
	bpPath := filepath.Join(jDir, docBeforePolishFilename)
	if !job.HasLayoutSnapshot {
		return "", mdpolish.PreflightReport{}, ErrNoLayoutSnapshot
	}
	origDoc, err := loadDocIRFromDisk(bpPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", mdpolish.PreflightReport{}, ErrNoLayoutSnapshot
		}
		return "", mdpolish.PreflightReport{}, err
	}

	job.Doc = origDoc
	if _, err := writeGzipJSONAtomic(filepath.Join(jDir, docIRFilename), job.Doc); err != nil {
		return "", mdpolish.PreflightReport{}, err
	}
	_ = os.Remove(bpPath)

	job.HasLayoutSnapshot = false
	job.LayoutPolished = false
	job.LayoutPolishAppliedOps = 0
	job.LayoutPolishSummary = ""
	job.UpdatedAt = time.Now()
	s.reassembleJob(job)
	storageBytes := s.recomputeStorageBytes(job, imgRows)

	if err := s.db.Model(&models.MarkdocxJob{}).
		Where("id = ? AND owner_user_id = ?", jobID, ownerUserID).
		Updates(map[string]any{
			"layout_polished":           false,
			"layout_polish_applied_ops": 0,
			"layout_polish_summary":     "",
			"has_layout_snapshot":       false,
			"markdown":                  job.Markdown,
			"preflight_json":            mustMarshalJSON(job.Preflight),
			"byte_size":                 len(job.Markdown),
			"storage_bytes":             storageBytes,
			"updated_at":                job.UpdatedAt,
		}).Error; err != nil {
		return "", mdpolish.PreflightReport{}, err
	}

	return job.Markdown, job.Preflight, nil
}

func (s *JobStore) SnapshotImageForRetry(ownerUserID uint, jobID, imgID string) (ImageFileMeta, mdpolish.ImageState, string, error) {
	var row models.MarkdocxJob
	if err := s.db.Select("id, glossary_hints").Where("id = ? AND owner_user_id = ?", jobID, ownerUserID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ImageFileMeta{}, mdpolish.ImageState{}, "", ErrJobNotFound
		}
		return ImageFileMeta{}, mdpolish.ImageState{}, "", err
	}

	var imgRow models.MarkdocxJobImage
	if err := s.db.Where("job_id = ? AND image_id = ?", jobID, imgID).First(&imgRow).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ImageFileMeta{}, mdpolish.ImageState{}, "", ErrImageNotFound
		}
		return ImageFileMeta{}, mdpolish.ImageState{}, "", err
	}

	var st mdpolish.ImageState
	if err := json.Unmarshal([]byte(imgRow.StateJSON), &st); err != nil {
		return ImageFileMeta{}, mdpolish.ImageState{}, "", fmt.Errorf("decode image state: %w", err)
	}

	var meta ImageFileMeta
	if strings.TrimSpace(imgRow.RelPath) != "" {
		if p, pErr := s.resolveSafeJobPath(jobID, imgRow.RelPath); pErr == nil {
			meta = ImageFileMeta{
				Path:        p,
				ContentType: imgRow.ContentType,
			}
		}
	}
	return meta, st, row.GlossaryHints, nil
}

func (s *JobStore) SnapshotExport(ownerUserID uint, jobID string) (string, string, error) {
	var row models.MarkdocxJob
	if err := s.db.Select("filename, markdown").Where("id = ? AND owner_user_id = ?", jobID, ownerUserID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", "", ErrJobNotFound
		}
		return "", "", err
	}
	return row.Filename, row.Markdown, nil
}

func (s *JobStore) SnapshotBundleExport(ownerUserID uint, jobID string) (string, string, []BundleAsset, error) {
	var row models.MarkdocxJob
	if err := s.db.Select("id, filename, markdown").Where("id = ? AND owner_user_id = ?", jobID, ownerUserID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", "", nil, ErrJobNotFound
		}
		return "", "", nil, err
	}

	var imgRows []models.MarkdocxJobImage
	if err := s.db.Where("job_id = ?", jobID).Order("seq_order ASC").Find(&imgRows).Error; err != nil {
		return "", "", nil, err
	}

	var assets []BundleAsset
	seen := make(map[string]struct{})
	for _, r := range imgRows {
		var st mdpolish.ImageState
		if err := json.Unmarshal([]byte(r.StateJSON), &st); err != nil {
			continue
		}
		if st.Skipped || st.Status == mdpolish.StatusSkipped || !st.KeepOriginal || st.AssetFilename == "" || r.RelPath == "" {
			continue
		}
		diskPath, err := s.resolveSafeJobPath(jobID, r.RelPath)
		if err != nil {
			continue
		}
		archivePath := "assets/" + st.AssetFilename
		if _, exists := seen[archivePath]; exists {
			continue
		}
		seen[archivePath] = struct{}{}
		assets = append(assets, BundleAsset{
			ArchivePath: archivePath,
			DiskPath:    diskPath,
		})
	}
	return row.Filename, row.Markdown, assets, nil
}

// LoadStats 返回当前运行中与总留存任务数及待处理 VLM 图片总数。
func (s *JobStore) LoadStats() (runningJobs int, totalJobs int, pendingVLMImages int) {
	var total int64
	if err := s.db.Model(&models.MarkdocxJob{}).Count(&total).Error; err != nil {
		log.Printf("[code-markdocx] 统计总任务数失败: %v", err)
	}
	totalJobs = int(total)

	// 已删除全部个人副本的转换仍计入运行负载。
	var load struct{ Running, Pending int }
	if err := s.db.Raw(`SELECT count(*) AS running, coalesce(sum(pending),0) AS pending FROM (
 SELECT c.id, max(j.progress_total - j.progress_done) AS pending
 FROM markdocx_conversions c LEFT JOIN markdocx_jobs j ON j.conversion_id=c.id
 WHERE c.status='running' GROUP BY c.id
 UNION ALL
 SELECT id, progress_total-progress_done FROM markdocx_jobs WHERE status='running' AND conversion_id=''
 ) AS active`).Scan(&load).Error; err != nil {
		log.Printf("统计运行负载失败: %v", err)
	}
	runningJobs, pendingVLMImages = load.Running, load.Pending
	return runningJobs, totalJobs, pendingVLMImages
}

// ReapExpiredOnce 清理所有已过期且非运行中的历史任务（同时删除磁盘目录与数据库记录）。
func (s *JobStore) ReapExpiredOnce(now time.Time) (int, error) {
	var expiredIDs []string
	if err := s.db.Model(&models.MarkdocxJob{}).
		Where("expires_at < ? AND status <> ?", now, string(JobRunning)).
		Pluck("id", &expiredIDs).Error; err != nil {
		return 0, err
	}

	reaped := 0
	for _, id := range expiredIDs {
		mu := s.jobMutex(id)
		mu.Lock()
		// 取得任务锁后复核到期时间，避免删除扫描期间已顺延的任务。
		removed := false
		err := s.db.Transaction(func(tx *gorm.DB) error {
			res := tx.Where("id = ? AND expires_at < ? AND status <> ?", id, now, JobRunning).Delete(&models.MarkdocxJob{})
			if res.Error != nil || res.RowsAffected == 0 {
				return res.Error
			}
			removed = true
			return tx.Where("job_id = ?", id).Delete(&models.MarkdocxJobImage{}).Error
		})
		if err == nil && removed {
			if dir, pathErr := s.jobDir(id); pathErr == nil {
				removeResource(dir)
			}
			reaped++
		}
		mu.Unlock()
		if err != nil {
			return reaped, err
		}
	}
	return reaped, s.reapLibrary(now)
}

func (s *JobStore) reapLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.reapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case now := <-ticker.C:
			if n, err := s.ReapExpiredOnce(now); err != nil {
				log.Printf("[code-markdocx] 定时清理过期任务失败: %v", err)
			} else if n > 0 {
				log.Printf("[code-markdocx] 定时清理过期历史任务: count=%d", n)
			}
		}
	}
}

// Close 停止后台清理协程并取消所有仍在运行中的 VLM 转译，但不删除任何已持久化目录。
func (s *JobStore) Close() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	s.wg.Wait()

	s.stateMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.cancels))
	for id, fn := range s.cancels {
		if fn != nil {
			cancels = append(cancels, fn)
		}
		delete(s.cancels, id)
	}
	s.stateMu.Unlock()

	for _, fn := range cancels {
		fn()
	}

	s.conversions.Wait()
	if _, err := s.RecoverInterruptedJobs(); err != nil {
		log.Printf("[code-markdocx] 停机标记中断任务失败: %v", err)
	}
}

func (s *JobStore) loadFullJobForOwnerLocked(ownerUserID uint, jobID string, withDoc bool) (*Job, []models.MarkdocxJobImage, error) {
	var row models.MarkdocxJob
	if err := s.db.Where("id = ? AND owner_user_id = ?", jobID, ownerUserID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, ErrJobNotFound
		}
		return nil, nil, err
	}
	return s.hydrateJobLocked(&row, withDoc)
}

func (s *JobStore) loadFullJobSystemLocked(jobID string, withDoc bool) (*Job, []models.MarkdocxJobImage, error) {
	var row models.MarkdocxJob
	if err := s.db.Where("id = ?", jobID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, ErrJobNotFound
		}
		return nil, nil, err
	}
	return s.hydrateJobLocked(&row, withDoc)
}

func (s *JobStore) hydrateJobLocked(row *models.MarkdocxJob, withDoc bool) (*Job, []models.MarkdocxJobImage, error) {
	var imgRows []models.MarkdocxJobImage
	if err := s.db.Where("job_id = ?", row.ID).Order("seq_order ASC").Find(&imgRows).Error; err != nil {
		return nil, nil, err
	}

	var opts JobOptions
	if err := json.Unmarshal([]byte(row.OptionsJSON), &opts); err != nil {
		log.Printf("[code-markdocx] 解析 OptionsJSON 失败(job=%s): %v", row.ID, err)
	}
	var fmtStats mdpolish.FormatStats
	if err := json.Unmarshal([]byte(row.FormatStatsJSON), &fmtStats); err != nil {
		log.Printf("[code-markdocx] 解析 FormatStatsJSON 失败(job=%s): %v", row.ID, err)
	}
	var preflight mdpolish.PreflightReport
	if err := json.Unmarshal([]byte(row.PreflightJSON), &preflight); err != nil {
		log.Printf("[code-markdocx] 解析 PreflightJSON 失败(job=%s): %v", row.ID, err)
	}

	jDir, err := s.jobDir(row.ID)
	if err != nil {
		return nil, nil, err
	}

	var doc *docxparser.DocumentIR
	if withDoc {
		doc, err = loadDocIRFromDisk(filepath.Join(jDir, docIRFilename))
		if err != nil {
			return nil, nil, err
		}
	}

	order := make([]string, 0, len(imgRows))
	images := make(map[string]*mdpolish.ImageState, len(imgRows))
	imageFiles := make(map[string]ImageFileMeta, len(imgRows))
	for _, r := range imgRows {
		order = append(order, r.ImageID)
		var st mdpolish.ImageState
		if err := json.Unmarshal([]byte(r.StateJSON), &st); err != nil {
			log.Printf("[code-markdocx] 解析 ImageState 失败(job=%s img=%s): %v", row.ID, r.ImageID, err)
		}
		images[r.ImageID] = &st
		if r.RelPath != "" {
			if p, pErr := s.resolveSafeJobPath(row.ID, r.RelPath); pErr == nil {
				imageFiles[r.ImageID] = ImageFileMeta{
					Path:        p,
					ContentType: r.ContentType,
				}
			}
		}
	}

	job := &Job{
		ID:                     row.ID,
		OwnerUserID:            row.OwnerUserID,
		OwnerName:              row.OwnerName,
		OwnerEmail:             row.OwnerEmail,
		Operator:               row.OwnerName,
		Filename:               row.Filename,
		FileSize:               row.FileSize,
		GlossaryHints:          row.GlossaryHints,
		Options:                opts,
		Status:                 JobStatus(row.Status),
		Error:                  row.Error,
		CreatedAt:              row.CreatedAt,
		UpdatedAt:              row.UpdatedAt,
		ExpiresAt:              row.ExpiresAt,
		WorkDir:                jDir,
		Doc:                    doc,
		FormatStats:            fmtStats,
		LayoutPolished:         row.LayoutPolished,
		LayoutPolishAppliedOps: row.LayoutPolishAppliedOps,
		LayoutPolishSummary:    row.LayoutPolishSummary,
		HasLayoutSnapshot:      row.HasLayoutSnapshot,
		ImageOrder:             order,
		Images:                 images,
		ImageFiles:             imageFiles,
		Markdown:               row.Markdown,
		Preflight:              preflight,
		StorageBytes:           row.StorageBytes,
		ProgressDone:           row.ProgressDone,
		ProgressTotal:          row.ProgressTotal,
	}
	return job, imgRows, nil
}

func (s *JobStore) reassembleJob(job *Job) {
	if job.Doc == nil {
		return
	}
	ordered := make([]*mdpolish.ImageState, 0, len(job.ImageOrder))
	for _, id := range job.ImageOrder {
		if st := job.Images[id]; st != nil {
			ordered = append(ordered, st)
		}
	}
	job.Markdown = mdpolish.Assemble(job.Doc, job.Images)
	job.Preflight = mdpolish.Analyze(job.Markdown, ordered, s.refDocMaxBytes)
}

func (s *JobStore) recomputeStorageBytes(job *Job, imgRows []models.MarkdocxJobImage) int64 {
	total := int64(len(job.Markdown))
	for _, r := range imgRows {
		total += r.FileSize
	}
	if jDir, err := s.jobDir(job.ID); err == nil {
		if info, err := os.Stat(filepath.Join(jDir, docIRFilename)); err == nil {
			total += info.Size()
		}
		if info, err := os.Stat(filepath.Join(jDir, docBeforePolishFilename)); err == nil {
			total += info.Size()
		}
	}
	job.StorageBytes = total
	return total
}

func (s *JobStore) GetJobMetaForReconvert(ownerUserID uint, id string) (*models.MarkdocxJob, error) {
	var row models.MarkdocxJob
	if err := s.db.Select("id, document_id, conversion_id, filename, glossary_hints, options_json").
		Where("id = ? AND owner_user_id = ?", id, ownerUserID).
		First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrJobNotFound
		}
		return nil, err
	}
	return &row, nil
}

func (s *JobStore) rowToDetail(row *models.MarkdocxJob, imgRows []models.MarkdocxJobImage) *JobDetail {
	sort.SliceStable(imgRows, func(i, j int) bool {
		return imgRows[i].SeqOrder < imgRows[j].SeqOrder
	})
	imgs := make([]*mdpolish.ImageState, 0, len(imgRows))
	for _, r := range imgRows {
		var st mdpolish.ImageState
		if err := json.Unmarshal([]byte(r.StateJSON), &st); err == nil {
			imgs = append(imgs, &st)
		}
	}

	var opts JobOptions
	if err := json.Unmarshal([]byte(row.OptionsJSON), &opts); err != nil {
		log.Printf("[code-markdocx] 解析 OptionsJSON 失败(job=%s): %v", row.ID, err)
	}
	var ns docxparser.NoiseStats
	if err := json.Unmarshal([]byte(row.NoiseStatsJSON), &ns); err != nil {
		log.Printf("[code-markdocx] 解析 NoiseStatsJSON 失败(job=%s): %v", row.ID, err)
	}
	var fs mdpolish.FormatStats
	if err := json.Unmarshal([]byte(row.FormatStatsJSON), &fs); err != nil {
		log.Printf("[code-markdocx] 解析 FormatStatsJSON 失败(job=%s): %v", row.ID, err)
	}
	var pf mdpolish.PreflightReport
	if err := json.Unmarshal([]byte(row.PreflightJSON), &pf); err != nil {
		log.Printf("[code-markdocx] 解析 PreflightJSON 失败(job=%s): %v", row.ID, err)
	}

	return &JobDetail{
		ID:                     row.ID,
		DocumentID:             row.DocumentID,
		Filename:               row.Filename,
		OwnerName:              row.OwnerName,
		GlossaryHints:          row.GlossaryHints,
		Options:                opts,
		Status:                 JobStatus(row.Status),
		Error:                  row.Error,
		CreatedAt:              row.CreatedAt,
		UpdatedAt:              row.UpdatedAt,
		ExpiresAt:              row.ExpiresAt,
		ProgressDone:           row.ProgressDone,
		ProgressTotal:          row.ProgressTotal,
		NoiseStats:             ns,
		FormatStats:            fs,
		LayoutPolished:         row.LayoutPolished,
		LayoutPolishAppliedOps: row.LayoutPolishAppliedOps,
		LayoutPolishSummary:    row.LayoutPolishSummary,
		StorageBytes:           row.StorageBytes,
		Images:                 imgs,
		Markdown:               row.Markdown,
		Preflight:              pf,
	}
}

func writeGzipJSONAtomic(targetPath string, v any) (int64, error) {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return 0, err
	}
	tmpFile, err := os.CreateTemp(dir, ".tmp-*.json.gz")
	if err != nil {
		return 0, err
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	gzw := gzip.NewWriter(tmpFile)
	enc := json.NewEncoder(gzw)
	if err := enc.Encode(v); err != nil {
		_ = gzw.Close()
		_ = tmpFile.Close()
		return 0, err
	}
	if err := gzw.Close(); err != nil {
		_ = tmpFile.Close()
		return 0, err
	}
	if err := tmpFile.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return 0, err
	}
	cleanupTmp = false
	if info, statErr := os.Stat(targetPath); statErr == nil {
		return info.Size(), nil
	}
	return 0, nil
}

func loadDocIRFromDisk(path string) (*docxparser.DocumentIR, error) {
	var doc docxparser.DocumentIR
	if err := readGzipJSON(path, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

func readGzipJSON(path string, dst any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gzr.Close()

	data, err := io.ReadAll(gzr)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func mustMarshalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func truncateStr(s string, maxLen int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= maxLen {
		return string(runes)
	}
	return string(runes[:maxLen])
}

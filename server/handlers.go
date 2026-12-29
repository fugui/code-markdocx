package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	commonAudit "code-common/backend/audit"
	commonModels "code-common/backend/models"
	commonVersion "code-common/backend/version"
	"code-markdocx/config"
	"code-markdocx/pkg/docxparser"
	"code-markdocx/pkg/imgprep"
	"code-markdocx/pkg/mdpolish"
	"code-markdocx/pkg/vlm"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type Handlers struct {
	cfg              *config.Config
	store            *JobStore
	vlmClient        *vlm.Client
	db               *gorm.DB
	mermaidValidator mdpolish.MermaidSyntaxValidator
	ownsValidator    bool
}

func NewHandlers(cfg *config.Config, store *JobStore, vlmClient *vlm.Client) *Handlers {
	mode := "auto"
	dir := ""
	if cfg != nil {
		mode = cfg.Convert.MermaidValidator
		dir = cfg.Convert.MermaidValidatorDir
	}
	return &Handlers{
		cfg:       cfg,
		store:     store,
		vlmClient: vlmClient,
		mermaidValidator: mdpolish.NewMermaidValidator(mdpolish.MermaidValidatorOptions{
			Mode:         mode,
			ValidatorDir: dir,
		}),
		ownsValidator: true,
	}
}

func (h *Handlers) WithDB(db *gorm.DB) *Handlers {
	h.db = db
	return h
}

// WithMermaidValidator overrides the Mermaid syntax validator (useful for tests or shared ownership).
func (h *Handlers) WithMermaidValidator(v mdpolish.MermaidSyntaxValidator) *Handlers {
	if h.ownsValidator && h.mermaidValidator != nil {
		_ = h.mermaidValidator.Close()
	}
	h.mermaidValidator = v
	h.ownsValidator = false
	return h
}

// Close releases any owned Mermaid validator runtime (e.g. Node subprocess).
func (h *Handlers) Close() error {
	if h != nil && h.ownsValidator && h.mermaidValidator != nil {
		return h.mermaidValidator.Close()
	}
	return nil
}

func (h *Handlers) mermaidValidatorBackend() string {
	if h != nil && h.mermaidValidator != nil {
		return h.mermaidValidator.Backend()
	}
	return mdpolish.MermaidBackendGo
}

func (h *Handlers) validateMermaid(ctx context.Context, code string) (bool, string) {
	if h != nil && h.mermaidValidator != nil {
		return h.mermaidValidator.Validate(ctx, code)
	}
	return mdpolish.ValidateMermaid(code)
}

func RegisterRoutes(r *gin.Engine, h *Handlers) {
	api := r.Group("/api")
	{
		// 免密探针与登录认证配置路由
		api.GET("/health", h.Health)
		api.GET("/auth/config", h.GetAuthConfig)
		api.POST("/login", h.Login)

		// 受保护路由（强制校验平台 JWT，并按 owner_user_id 严格隔离）
		protected := api.Group("")
		protected.Use(h.requireAuthenticatedUser())
		protected.Use(commonAudit.Middleware(config.ModuleKey))
		h.registerAdmin(protected)
		{
			protected.GET("/auth/me", h.GetMe)
			protected.GET("/jobs", h.ListJobs)
			protected.POST("/jobs", h.CreateJob)
			protected.GET("/jobs/:id", h.GetJob)
			protected.POST("/jobs/:id/reconvert", h.ReconvertJob)
			protected.DELETE("/jobs/:id", h.DeleteJob)
			protected.POST("/jobs/:id/extend", h.ExtendJobRetention)
			protected.GET("/jobs/:id/images/:img_id", h.GetImage)
			protected.POST("/jobs/:id/images/keep-originals", h.KeepOriginalsBatch)
			protected.PATCH("/jobs/:id/images/:img_id", h.PatchImage)
			protected.POST("/jobs/:id/images/:img_id/retry", h.RetryImage)
			protected.POST("/jobs/:id/layout-polish", h.PolishJobLayout)
			protected.POST("/jobs/:id/layout-polish/revert", h.RevertJobLayoutPolish)
			protected.GET("/jobs/:id/export", h.ExportJob)
		}
	}
}

func (h *Handlers) Health(c *gin.Context) {
	info := commonVersion.Get()
	c.JSON(http.StatusOK, gin.H{
		"status":                  "ok",
		"version":                 config.AppVersion,
		"commit_id":               info.CommitID,
		"build_time":              info.BuildTime,
		"full_version":            info.Full,
		"vlm_configured":          h.cfg.VLM.IsConfigured(),
		"vlm_model":               h.cfg.VLM.Model,
		"mermaid_validator":       h.mermaidValidatorBackend(),
		"soffice_available":       imgprep.DetectSoffice(h.cfg.Convert.SofficePath) != "",
		"max_upload_mb":           h.cfg.Server.MaxUploadMB,
		"ref_doc_max_bytes":       h.cfg.Convert.RefDocMaxBytes,
		"retention_days":          h.cfg.Storage.EffectiveRetentionDays(),
		"asset_retention_days":    h.store.assetRetentionDays,
		"auth_required":           true,
		"standalone_mode":         h.cfg.Auth.StandaloneMode,
		"max_jobs_per_user":       h.cfg.Storage.MaxJobsPerUser,
		"max_storage_mb_per_user": h.cfg.Storage.MaxStorageMBPerUser,
	})
}

func (h *Handlers) ListJobs(c *gin.Context) {
	ownerID, _, _, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	page, _ := strconv.Atoi(strings.TrimSpace(c.Query("page")))
	pageSize, _ := strconv.Atoi(strings.TrimSpace(c.Query("page_size")))
	res, err := h.store.ListJobs(ownerID, ListJobsQuery{
		Page:     page,
		PageSize: pageSize,
		Keyword:  strings.TrimSpace(c.Query("q")),
		Status:   strings.TrimSpace(c.Query("status")),
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询任务列表失败: " + err.Error()})
		return
	}
	c.JSON(http.StatusOK, res)
}

func (h *Handlers) CreateJob(c *gin.Context) {
	ownerID, ownerName, ownerEmail, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	maxBytes := h.cfg.Server.MaxUploadMB * 1024 * 1024
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes+(1<<20))

	fileHeader, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请上传 .docx 文件: " + err.Error()})
		return
	}
	filename := filepath.Base(fileHeader.Filename)
	if !strings.EqualFold(filepath.Ext(filename), ".docx") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "仅支持 .docx 格式文档（老版 .doc 请先用 Word/WPS 另存为 .docx）"})
		return
	}
	if fileHeader.Size > maxBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": fmt.Sprintf("文件超过限制 (%d MB)", h.cfg.Server.MaxUploadMB)})
		return
	}

	f, err := fileHeader.Open()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无法读取上传文件"})
		return
	}
	defer f.Close()

	docxBytes, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "读取上传文件内容失败"})
		return
	}
	if int64(len(docxBytes)) > maxBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": fmt.Sprintf("文件超过限制 (%d MB)", h.cfg.Server.MaxUploadMB)})
		return
	}

	opts := JobOptions{
		StripTOC:                 parseBoolForm(c.PostForm("strip_toc"), h.cfg.Convert.StripTOC),
		StripCover:               parseBoolForm(c.PostForm("strip_cover"), h.cfg.Convert.StripCover),
		StripRevisionTable:       parseBoolForm(c.PostForm("strip_revision_table"), h.cfg.Convert.StripRevisionTable),
		SkipVLM:                  parseBoolForm(c.PostForm("skip_vlm"), false),
		KeepUnconvertedOriginals: parseBoolForm(c.PostForm("keep_unconverted_originals"), false),
		AILayoutPolish:           parseBoolForm(c.PostForm("ai_layout_polish"), false),
	}
	glossary := strings.TrimSpace(c.PostForm("glossary"))

	jobID := uuid.NewString()
	operator := formatOperatorDisplay(ownerID, ownerName, ownerEmail)
	user := &Job{
		ID: jobID, OwnerUserID: ownerID, OwnerName: ownerName, OwnerEmail: ownerEmail,
		Filename: filename, FileSize: int64(len(docxBytes)), Operator: operator,
		Options: opts, GlossaryHints: glossary,
	}
	if err := h.submit(docxBytes, user, parseBoolForm(c.PostForm("force_reconvert"), false)); err != nil {
		switch {
		case errors.Is(err, errParseDocument):
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		case errors.Is(err, ErrTooManyJobs), errors.Is(err, ErrTooManyUserRunningJobs), errors.Is(err, ErrUserQuotaExceeded), errors.Is(err, ErrStorageQuotaExceeded):
			c.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
		default:
			log.Printf("创建转换任务失败 job=%s: %v", jobID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "创建转换任务失败"})
		}
		return
	}
	detail, err := h.store.GetDetail(ownerID, jobID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	running, _, pending := h.store.LoadStats()
	log.Printf("[code-markdocx] 开始转换: job=%s user=%s ip=%s file=%q size=%s images=%d(待VLM:%d) | 服务器负载: running_jobs=%d/%d, pending_vlm_images=%d",
		jobID, operator, c.ClientIP(), filename, formatLogSize(user.FileSize), len(detail.Images),
		detail.Preflight.ImageStats.Pending, running, h.store.maxRunningJobs, pending)
	commonAudit.SetAuditContext(
		c,
		config.ModuleKey,
		"create_job",
		commonModels.AuditLevelP2,
		fmt.Sprintf("上传并创建文档转换任务: %s", filename),
		"job",
		jobID,
		filename,
		nil,
		gin.H{"filename": filename, "images": len(detail.Images), "status": detail.Status},
	)
	c.JSON(http.StatusCreated, detail)
}

func (h *Handlers) ReconvertJob(c *gin.Context) {
	ownerID, _, _, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	jobID := c.Param("id")
	row, err := h.store.GetJobMetaForReconvert(ownerID, jobID)
	if err != nil {
		if errors.Is(err, ErrJobNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已过期"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询任务信息失败"})
		return
	}
	docID := strings.TrimSpace(row.DocumentID)
	if docID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "该历史任务未保留原件文件，请重新上传 .docx 转换"})
		return
	}

	opts := JobOptions{
		StripTOC:           h.cfg.Convert.StripTOC,
		StripCover:         h.cfg.Convert.StripCover,
		StripRevisionTable: h.cfg.Convert.StripRevisionTable,
	}
	if strings.TrimSpace(row.OptionsJSON) != "" {
		var parsedOpts JobOptions
		if err := json.Unmarshal([]byte(row.OptionsJSON), &parsedOpts); err != nil {
			log.Printf("[code-markdocx] 解析任务 OptionsJSON 失败(job=%s): %v", jobID, err)
		} else {
			opts = parsedOpts
		}
	}

	detail, convID, mode, ok := h.submitReconvert(c, docID, opts, row.GlossaryHints, row.Filename)
	if !ok {
		return
	}

	commonAudit.SetAuditContext(
		c,
		config.ModuleKey,
		"reconvert_job",
		commonModels.AuditLevelP2,
		fmt.Sprintf("重新转换文档任务: %s", detail.Filename),
		"job",
		detail.ID,
		detail.Filename,
		gin.H{"source_job_id": jobID, "document_id": docID},
		gin.H{"job_id": detail.ID, "conversion_id": convID, "mode": mode, "status": detail.Status},
	)
	c.JSON(http.StatusCreated, detail)
}

var errParseDocument = errors.New("解析 .docx 失败")

func (h *Handlers) prepare(docxBytes []byte, opts JobOptions, glossary, workDir string) (*Job, batchInputs, bool, error) {
	doc, err := docxparser.ParseBytes(docxBytes, docxparser.ParseOptions{
		StripTOC:           opts.StripTOC,
		StripCover:         opts.StripCover,
		StripRevisionTable: opts.StripRevisionTable,
	})
	if err != nil {
		return nil, batchInputs{}, false, fmt.Errorf("%w: %v", errParseDocument, err)
	}
	formatStats := mdpolish.FormatDocument(doc)

	imgDir := filepath.Join(workDir, "images")
	prepped, err := imgprep.PrepareImages(doc.Images, imgprep.PrepOptions{
		MinImagePx:          h.cfg.Convert.MinImagePx,
		MaxImageDim:         h.cfg.Convert.MaxImageDim,
		DedupeLogoThreshold: h.cfg.Convert.DedupeLogoThreshold,
		SofficePath:         h.cfg.Convert.SofficePath,
		OutputDir:           imgDir,
	})
	if err != nil {
		return nil, batchInputs{}, false, err
	}
	partial := false
	states := make(map[string]*mdpolish.ImageState, len(prepped))
	imageOrder := make([]string, 0, len(prepped))
	imageFiles := make(map[string]ImageFileMeta, len(prepped))
	var vlmInputs []vlm.ConvertImageInput
	var codeTasks []mdpolish.CodePolishTask

	vlmConfigured := h.cfg.VLM.IsConfigured() && h.vlmClient != nil

	for _, p := range prepped {
		a := p.Asset
		partial = partial || p.DecodeFailed
		// 任务只保留预处理后的图片，释放解压后的原始图片引用。
		a.RawBytes = nil
		imageOrder = append(imageOrder, a.ID)
		assetFilename := ""
		hasImageFile := false
		if p.PreparedPath != "" {
			assetFilename = filepath.Base(p.PreparedPath)
			imageFiles[a.ID] = ImageFileMeta{
				Path: filepath.Join("images", assetFilename), ContentType: p.PreparedCT,
				Digest: fmt.Sprintf("%x", sha256.Sum256(p.PreparedData)),
			}
			hasImageFile = true
		}
		st := &mdpolish.ImageState{
			ImageID:           a.ID,
			OrigFilename:      a.OrigFilename,
			SectionPath:       a.SectionPath,
			Caption:           a.Caption,
			ContextBefore:     a.ContextBefore,
			ContextAfter:      a.ContextAfter,
			Width:             a.Width,
			Height:            a.Height,
			Status:            mdpolish.StatusPending,
			Skipped:           a.PreSkipped,
			SkipReason:        a.SkipReason,
			AssetFilename:     assetFilename,
			HasImageFile:      hasImageFile,
			UnsupportedVector: a.UnsupportedVector,
			VectorWarning:     a.VectorWarning,
		}
		switch {
		case a.PreSkipped:
			st.Status = mdpolish.StatusSkipped
		case a.UnsupportedVector:
			partial = true
			st.Status = mdpolish.StatusUnsupportedVector
		case opts.SkipVLM:
			if opts.KeepUnconvertedOriginals && hasImageFile {
				st.KeepOriginal = true
				st.Skipped = false
				st.SkipReason = ""
				st.Status = mdpolish.StatusDone
			} else {
				st.Status = mdpolish.StatusSkipped
				st.Skipped = true
				st.SkipReason = "已选择跳过 VLM 识图"
			}
		case !vlmConfigured:
			partial = true
			if opts.KeepUnconvertedOriginals && hasImageFile {
				st.KeepOriginal = true
				st.Skipped = false
				st.Error = ""
				st.Status = mdpolish.StatusDone
			} else {
				st.Status = mdpolish.StatusFailed
				st.Error = "服务端 config.yaml 未配置有效 VLM (base_url / api_key / model)"
			}
		default:
			st.Status = mdpolish.StatusProcessing
			vlmInputs = append(vlmInputs, vlm.ConvertImageInput{
				ImageID:       a.ID,
				ImageBytes:    p.PreparedData,
				ContentType:   p.PreparedCT,
				SectionPath:   a.SectionPath,
				Caption:       a.Caption,
				ContextBefore: a.ContextBefore,
				ContextAfter:  a.ContextAfter,
				GlossaryHints: glossary,
			})
		}
		states[a.ID] = st
	}

	var layoutChunks []vlm.LayoutPolishInput
	if !opts.SkipVLM && vlmConfigured {
		codeTasks = mdpolish.ExtractCodePolishTasks(doc, glossary, 12)
		if opts.AILayoutPolish {
			layoutChunks = mdpolish.ExtractLayoutPolishChunks(doc, glossary, 8)
		}
	}
	totalProgress := len(vlmInputs) + len(codeTasks) + len(layoutChunks)

	base := &Job{
		Options: opts, Doc: doc, FormatStats: formatStats, Status: JobDone, ProgressTotal: totalProgress,
		ImageOrder: imageOrder, Images: states, ImageFiles: imageFiles,
	}
	if totalProgress > 0 {
		base.Status = JobRunning
	}
	return base, batchInputs{vlmInputs, codeTasks, layoutChunks}, partial, nil
}

func (h *Handlers) runBatchVLM(ctx context.Context, run *conversionRun, batch batchInputs) {
	inputs, codeTasks, layoutChunks := batch.images, batch.code, batch.layout
	if len(inputs) > 0 {
		inputByID := make(map[string]vlm.ConvertImageInput, len(inputs))
		for _, in := range inputs {
			inputByID[in.ImageID] = in
		}
		vlm.ProcessBatch(ctx, h.vlmClient, inputs, h.cfg.VLM.MaxConcurrency, func(prog vlm.BatchProgress) {
			var outcome mdpolish.MermaidRepairOutcome
			hasOutcome := false
			if prog.Err == nil && prog.Result != nil {
				outcome = mdpolish.ValidateAndRepairMermaid(ctx, inputByID[prog.ImageID], prog.Result, mdpolish.MermaidRepairOptions{
					VLMClient:         h.vlmClient,
					Validator:         h.mermaidValidator,
					MaxRepairAttempts: h.cfg.Convert.MermaidMaxRepairs,
				})
				hasOutcome = true
			}
			run.update(false, prog.Err != nil || prog.Result == nil, func(job *Job) {
				job.ProgressDone = max(job.ProgressDone, prog.Done)
				st := job.Images[prog.ImageID]
				if st == nil {
					return
				}
				if prog.Err != nil {
					st.Status = mdpolish.StatusFailed
					st.Error = prog.Err.Error()
				} else if hasOutcome {
					applyVLMResult(st, outcome.Result)
					if outcome.Valid {
						st.MermaidError = ""
					} else {
						st.MermaidError = outcome.Error
						st.Confidence = vlm.ConfidenceLow
						log.Printf("[code-markdocx] Mermaid 校验未通过: job=%s img=%s backend=%s repairs=%d err=%q",
							job.ID, st.ImageID, outcome.ValidatorUsed, outcome.RepairAttempts, outcome.Error)
					}
				} else {
					applyVLMResult(st, prog.Result)
				}
				if job.Options.KeepUnconvertedOriginals && mdpolish.IsUnconvertedToStructured(st) {
					st.KeepOriginal = true
					st.Skipped = false
					st.SkipReason = ""
					st.Error = ""
					st.Status = mdpolish.StatusDone
				}
			})
		})
	}

	if len(codeTasks) > 0 && ctx.Err() == nil {
		baseDone := len(inputs)
		codeInputs := make([]vlm.CodePolishInput, 0, len(codeTasks))
		for _, t := range codeTasks {
			codeInputs = append(codeInputs, t.Input)
		}
		codeResults := vlm.ProcessCodePolishBatch(ctx, h.vlmClient, codeInputs, h.cfg.VLM.MaxConcurrency, func(prog vlm.CodePolishProgress) {
			run.update(false, prog.Err != nil || prog.Result == nil, func(job *Job) {
				job.ProgressDone = max(job.ProgressDone, baseDone+prog.Done)
			})
		})
		if len(codeResults) > 0 {
			run.update(true, false, func(job *Job) {
				mdpolish.ApplyCodePolishResults(job.Doc, codeTasks, codeResults)
			})
		}
	}

	if len(layoutChunks) > 0 && ctx.Err() == nil {
		baseDone := len(inputs) + len(codeTasks)
		layoutResults, layoutErr := vlm.ProcessLayoutPolishBatch(ctx, h.vlmClient, layoutChunks, h.cfg.VLM.MaxConcurrency, func(prog vlm.LayoutPolishProgress) {
			run.update(false, prog.Err != nil || prog.Result == nil, func(job *Job) {
				job.ProgressDone = max(job.ProgressDone, baseDone+prog.Done)
			})
		})
		if layoutErr == nil && len(layoutResults) > 0 {
			allOps, orderedIDs := collectLayoutOps(layoutChunks, layoutResults)
			run.update(true, false, func(job *Job) {
				if job.Doc == nil {
					return
				}
				snapshot := mdpolish.CloneDocumentIR(job.Doc)
				applied := mdpolish.ApplyLayoutPolishOps(job.Doc, allOps)
				if applied > 0 {
					if job.DocBeforeLayoutPolish == nil {
						job.DocBeforeLayoutPolish = snapshot
					}
					job.LayoutPolished = true
					job.LayoutPolishAppliedOps += applied
				}
				job.LayoutPolishSummary = mdpolish.CombineLayoutSummaries(layoutResults, orderedIDs, applied)
			})
		}
	}

	run.finish(ctx)
}

func applyVLMResult(st *mdpolish.ImageState, res *vlm.VLMResult) {
	if res == nil {
		return
	}
	st.Status = mdpolish.StatusDone
	st.Error = ""
	st.Category = res.Category
	st.DiagramType = res.DiagramType
	st.MermaidCode = res.MermaidCode
	st.MarkdownTable = res.MarkdownTable
	st.CodeLanguage = res.CodeLanguage
	st.CodeContent = res.CodeContent
	st.Summary = res.Summary
	st.Confidence = res.Confidence
	st.Notes = res.Notes
	if res.RecommendedSkip {
		st.Skipped = true
		st.Status = mdpolish.StatusSkipped
		st.SkipReason = "VLM 判定为非架构装饰/界面图"
	} else {
		st.Skipped = false
		st.SkipReason = ""
	}
}

func (h *Handlers) GetJob(c *gin.Context) {
	ownerID, _, _, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	detail, err := h.store.GetDetail(ownerID, c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已过期"})
		return
	}
	c.JSON(http.StatusOK, detail)
}

func (h *Handlers) DeleteJob(c *gin.Context) {
	ownerID, _, _, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	jobID := c.Param("id")
	if err := h.store.DeleteJob(ownerID, jobID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已清理"})
		return
	}
	commonAudit.SetAuditContext(
		c,
		config.ModuleKey,
		"delete_job",
		commonModels.AuditLevelP1,
		fmt.Sprintf("删除转换任务: %s", jobID),
		"job",
		jobID,
		jobID,
		nil,
		nil,
	)
	c.JSON(http.StatusOK, gin.H{"deleted": true})
}

func (h *Handlers) ExtendJobRetention(c *gin.Context) {
	ownerID, _, _, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	jobID := c.Param("id")
	days := h.cfg.Storage.EffectiveRetentionDays()
	newExpires, err := h.store.ExtendRetention(ownerID, jobID, days)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已过期"})
		return
	}
	commonAudit.SetAuditContext(
		c,
		config.ModuleKey,
		"extend_retention",
		commonModels.AuditLevelP2,
		fmt.Sprintf("顺延任务保留期 %d 天: %s", days, jobID),
		"job",
		jobID,
		jobID,
		nil,
		gin.H{"expires_at": newExpires, "retention_days": days},
	)
	c.JSON(http.StatusOK, gin.H{
		"id":             jobID,
		"expires_at":     newExpires,
		"retention_days": days,
	})
}

func (h *Handlers) GetImage(c *gin.Context) {
	ownerID, _, _, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	meta, err := h.store.GetImageFile(ownerID, c.Param("id"), c.Param("img_id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "图片不存在或为无法预览的矢量图"})
		return
	}
	if meta.ContentType != "" {
		c.Header("Content-Type", meta.ContentType)
	}
	c.Header("Cache-Control", "private, no-store")
	c.File(meta.Path)
}

type patchImageReq struct {
	Category      *vlm.DiagramCategory `json:"category"`
	DiagramType   *vlm.DiagramType     `json:"diagram_type"`
	MermaidCode   *string              `json:"mermaid_code"`
	MarkdownTable *string              `json:"markdown_table"`
	CodeLanguage  *string              `json:"code_language"`
	CodeContent   *string              `json:"code_content"`
	Summary       *string              `json:"summary"`
	Skipped       *bool                `json:"skipped"`
	KeepOriginal  *bool                `json:"keep_original"`
}

func (h *Handlers) PatchImage(c *gin.Context) {
	var req patchImageReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数无效: " + err.Error()})
		return
	}

	ownerID, _, _, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	jobID := c.Param("id")
	imgID := c.Param("img_id")
	if req.KeepOriginal != nil && *req.KeepOriginal {
		meta, prevState, _, snapErr := h.store.SnapshotImageForRetry(ownerID, jobID, imgID)
		if snapErr != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "任务或图片不存在"})
			return
		}
		if !prevState.HasImageFile || prevState.AssetFilename == "" || meta.Path == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "该图片无可用原图文件，无法引用原图"})
			return
		}
	}

	// Pre-validate Mermaid outside the store mutex to avoid blocking concurrent job reads.
	shouldUpdateMermaidErr := false
	patchedMermaidErr := ""
	if req.MermaidCode != nil || req.Category != nil {
		_, prevState, _, snapErr := h.store.SnapshotImageForRetry(ownerID, jobID, imgID)
		if snapErr != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "任务或图片不存在"})
			return
		}
		effCategory := prevState.Category
		if req.Category != nil {
			effCategory = *req.Category
		}
		effCode := prevState.MermaidCode
		if req.MermaidCode != nil {
			effCode = *req.MermaidCode
		}
		shouldUpdateMermaidErr = true
		if effCategory != vlm.CategoryTableShot &&
			effCategory != vlm.CategoryCodeShot &&
			effCategory != vlm.CategoryUIOrDecorative &&
			strings.TrimSpace(effCode) != "" {
			if valid, reason := h.validateMermaid(c.Request.Context(), effCode); !valid {
				patchedMermaidErr = reason
			}
		}
	}

	st, md, preflight, err := h.store.UpdateImage(ownerID, jobID, imgID, func(st *mdpolish.ImageState) {
		if req.Category != nil {
			st.Category = *req.Category
		}
		if req.DiagramType != nil {
			st.DiagramType = *req.DiagramType
		}
		if req.MermaidCode != nil {
			st.MermaidCode = *req.MermaidCode
		}
		if shouldUpdateMermaidErr {
			st.MermaidError = patchedMermaidErr
		}
		if req.MarkdownTable != nil {
			st.MarkdownTable = *req.MarkdownTable
		}
		if req.CodeLanguage != nil {
			st.CodeLanguage = *req.CodeLanguage
		}
		if req.CodeContent != nil {
			st.CodeContent = *req.CodeContent
		}
		if req.Summary != nil {
			st.Summary = *req.Summary
		}
		if req.KeepOriginal != nil {
			st.KeepOriginal = *req.KeepOriginal
			if *req.KeepOriginal {
				st.Skipped = false
				st.SkipReason = ""
				st.Error = ""
				st.Status = mdpolish.StatusDone
			}
		}
		if req.Skipped != nil {
			st.Skipped = *req.Skipped
			if *req.Skipped {
				st.KeepOriginal = false
				st.Status = mdpolish.StatusSkipped
				if st.SkipReason == "" {
					st.SkipReason = "人工跳过"
				}
			} else if !st.UnsupportedVector {
				st.Status = mdpolish.StatusDone
				st.SkipReason = ""
			}
		} else if !st.Skipped && !st.UnsupportedVector {
			st.Status = mdpolish.StatusDone
		}
	})
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务或图片不存在"})
		return
	}

	commonAudit.SetAuditContext(
		c,
		config.ModuleKey,
		"patch_image",
		commonModels.AuditLevelP2,
		fmt.Sprintf("编辑图片转译内容: %s/%s", jobID, imgID),
		"job_image",
		imgID,
		jobID+"/"+imgID,
		nil,
		gin.H{"status": st.Status, "skipped": st.Skipped, "keep_original": st.KeepOriginal},
	)
	c.JSON(http.StatusOK, gin.H{
		"image":     st,
		"markdown":  md,
		"preflight": preflight,
	})
}

type keepOriginalsBatchReq struct {
	ImageIDs     []string `json:"image_ids"`
	KeepOriginal *bool    `json:"keep_original"`
}

func (h *Handlers) KeepOriginalsBatch(c *gin.Context) {
	var req keepOriginalsBatchReq
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数无效: " + err.Error()})
			return
		}
	}
	enable := true
	if req.KeepOriginal != nil {
		enable = *req.KeepOriginal
	}

	targetSet := make(map[string]struct{}, len(req.ImageIDs))
	for _, id := range req.ImageIDs {
		if strings.TrimSpace(id) != "" {
			targetSet[id] = struct{}{}
		}
	}

	ownerID, _, _, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	jobID := c.Param("id")
	imgs, md, preflight, updated, err := h.store.UpdateImagesBatch(ownerID, jobID, func(job *Job) int {
		count := 0
		for _, id := range job.ImageOrder {
			st := job.Images[id]
			if st == nil {
				continue
			}
			if len(targetSet) > 0 {
				if _, ok := targetSet[id]; !ok {
					continue
				}
				if enable && (!st.HasImageFile || st.AssetFilename == "" || st.UnsupportedVector) {
					continue
				}
			} else if enable {
				if !mdpolish.IsUnconvertedToStructured(st) {
					continue
				}
			} else if !st.KeepOriginal {
				continue
			}

			if enable {
				st.KeepOriginal = true
				st.Skipped = false
				st.SkipReason = ""
				st.Error = ""
				st.Status = mdpolish.StatusDone
			} else {
				st.KeepOriginal = false
			}
			count++
		}
		return count
	})
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已过期"})
		return
	}

	commonAudit.SetAuditContext(
		c,
		config.ModuleKey,
		"batch_keep_originals",
		commonModels.AuditLevelP2,
		fmt.Sprintf("批量切换引用原图(%v): %s (更新 %d 张)", enable, jobID, updated),
		"job",
		jobID,
		jobID,
		nil,
		gin.H{"keep_original": enable, "updated_count": updated},
	)
	c.JSON(http.StatusOK, gin.H{
		"images":        imgs,
		"markdown":      md,
		"preflight":     preflight,
		"updated_count": updated,
	})
}

type retryImageReq struct {
	MermaidError string `json:"mermaid_error"`
	Instruction  string `json:"instruction"`
}

func (h *Handlers) RetryImage(c *gin.Context) {
	if !h.cfg.VLM.IsConfigured() || h.vlmClient == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "服务端 config.yaml 未配置有效 VLM 模型"})
		return
	}
	var req retryImageReq
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数无效: " + err.Error()})
			return
		}
	}

	ownerID, _, _, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	jobID := c.Param("id")
	imgID := c.Param("img_id")
	meta, prevState, glossary, err := h.store.SnapshotImageForRetry(ownerID, jobID, imgID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务或图片不存在"})
		return
	}
	if meta.Path == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "该图片无可用位图文件（可能是未转换矢量图）"})
		return
	}
	imgBytes, err := os.ReadFile(meta.Path)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取图片文件失败"})
		return
	}

	convInput := vlm.ConvertImageInput{
		ImageID:       imgID,
		ImageBytes:    imgBytes,
		ContentType:   meta.ContentType,
		SectionPath:   prevState.SectionPath,
		Caption:       prevState.Caption,
		ContextBefore: prevState.ContextBefore,
		ContextAfter:  prevState.ContextAfter,
		GlossaryHints: glossary,
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(h.cfg.VLM.TimeoutSeconds)*time.Second)
	defer cancel()

	var res *vlm.VLMResult
	if strings.TrimSpace(req.MermaidError) != "" || strings.TrimSpace(req.Instruction) != "" || prevState.MermaidCode != "" || prevState.CodeContent != "" {
		res, err = h.vlmClient.RepairImage(ctx, vlm.RepairImageInput{
			ConvertImageInput: convInput,
			PreviousResult: &vlm.VLMResult{
				Category:      prevState.Category,
				DiagramType:   prevState.DiagramType,
				MermaidCode:   prevState.MermaidCode,
				MarkdownTable: prevState.MarkdownTable,
				CodeLanguage:  prevState.CodeLanguage,
				CodeContent:   prevState.CodeContent,
				Summary:       prevState.Summary,
			},
			MermaidError: req.MermaidError,
			Instruction:  req.Instruction,
		})
	} else {
		res, err = h.vlmClient.ConvertImage(ctx, convInput)
	}
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "VLM 调用失败: " + err.Error()})
		return
	}

	retryMaxRepairs := h.cfg.Convert.MermaidMaxRepairs
	if retryMaxRepairs > 1 {
		retryMaxRepairs = 1
	}
	outcome := mdpolish.ValidateAndRepairMermaid(ctx, convInput, res, mdpolish.MermaidRepairOptions{
		VLMClient:         h.vlmClient,
		Validator:         h.mermaidValidator,
		MaxRepairAttempts: retryMaxRepairs,
	})

	st, md, preflight, err := h.store.UpdateImage(ownerID, jobID, imgID, func(st *mdpolish.ImageState) {
		applyVLMResult(st, outcome.Result)
		if outcome.Valid {
			st.MermaidError = ""
		} else {
			st.MermaidError = outcome.Error
			st.Confidence = vlm.ConfidenceLow
		}
		st.KeepOriginal = false
		// User explicitly requested retry, so don't auto-skip even if VLM suggested skip.
		if st.Skipped {
			st.Skipped = false
			st.Status = mdpolish.StatusDone
			st.SkipReason = ""
		}
	})
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
		return
	}

	commonAudit.SetAuditContext(
		c,
		config.ModuleKey,
		"retry_image",
		commonModels.AuditLevelP2,
		fmt.Sprintf("AI 重转单张图片: %s/%s", jobID, imgID),
		"job_image",
		imgID,
		jobID+"/"+imgID,
		nil,
		gin.H{"status": st.Status, "category": st.Category},
	)
	c.JSON(http.StatusOK, gin.H{
		"image":     st,
		"markdown":  md,
		"preflight": preflight,
	})
}

func collectLayoutOps(
	chunks []vlm.LayoutPolishInput,
	results map[string]*vlm.LayoutPolishResult,
) ([]vlm.LayoutPolishOp, []string) {
	orderedIDs := make([]string, 0, len(chunks))
	var allOps []vlm.LayoutPolishOp
	for _, ch := range chunks {
		orderedIDs = append(orderedIDs, ch.ChunkID)
		if res := results[ch.ChunkID]; res != nil && len(res.Ops) > 0 {
			allOps = append(allOps, res.Ops...)
		}
	}
	return allOps, orderedIDs
}

func (h *Handlers) PolishJobLayout(c *gin.Context) {
	if !h.cfg.VLM.IsConfigured() || h.vlmClient == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "服务端 config.yaml 未配置有效 VLM 模型"})
		return
	}

	ownerID, _, _, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	jobID := c.Param("id")
	docSnap, glossary, err := h.store.BeginLayoutPolish(ownerID, jobID)
	if err != nil {
		switch {
		case errors.Is(err, ErrJobNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已过期"})
		case errors.Is(err, ErrJobRunning):
			c.JSON(http.StatusConflict, gin.H{"error": "任务仍在后台转译中，请等待完成后再执行 AI 排版优化"})
		case errors.Is(err, ErrLayoutPolishInProgress):
			c.JSON(http.StatusConflict, gin.H{"error": "AI 排版优化正在进行中，请勿重复提交"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		}
		return
	}

	chunks := mdpolish.ExtractLayoutPolishChunks(docSnap, glossary, 8)
	if len(chunks) == 0 {
		md, preflight, applied, totalApplied, polished, summary, finishErr := h.store.FinishLayoutPolish(
			ownerID,
			jobID,
			nil,
			"当前文档不包含可优化的正文段落结构",
		)
		if finishErr != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已过期"})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"markdown":                  md,
			"preflight":                 preflight,
			"applied_ops":               applied,
			"layout_polished":           polished,
			"layout_polish_applied_ops": totalApplied,
			"layout_polish_summary":     summary,
		})
		return
	}

	start := time.Now()
	timeout := time.Duration(h.cfg.VLM.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	if len(chunks) > 1 {
		timeout *= 2
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
	defer cancel()

	results, batchErr := vlm.ProcessLayoutPolishBatch(ctx, h.vlmClient, chunks, h.cfg.VLM.MaxConcurrency, nil)
	if batchErr != nil {
		h.store.CancelLayoutPolishFlag(jobID)
		c.JSON(http.StatusBadGateway, gin.H{"error": "AI 排版优化调用失败: " + batchErr.Error()})
		return
	}

	allOps, orderedIDs := collectLayoutOps(chunks, results)
	rawSummary := mdpolish.CombineLayoutSummaries(results, orderedIDs, len(allOps))
	md, preflight, applied, totalApplied, polished, finalSummary, finishErr := h.store.FinishLayoutPolish(
		ownerID,
		jobID,
		allOps,
		rawSummary,
	)
	if finishErr != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已过期"})
		return
	}

	log.Printf(
		"[code-markdocx] AI 排版优化: job=%s elapsed=%s chunks=%d ops=%d applied=%d",
		jobID, time.Since(start).Round(time.Millisecond), len(chunks), len(allOps), applied,
	)

	commonAudit.SetAuditContext(
		c,
		config.ModuleKey,
		"layout_polish",
		commonModels.AuditLevelP2,
		fmt.Sprintf("执行 AI 结构化排版优化: %s (应用 %d 处)", jobID, applied),
		"job",
		jobID,
		jobID,
		nil,
		gin.H{"applied_ops": applied, "total_applied": totalApplied},
	)
	c.JSON(http.StatusOK, gin.H{
		"markdown":                  md,
		"preflight":                 preflight,
		"applied_ops":               applied,
		"layout_polished":           polished,
		"layout_polish_applied_ops": totalApplied,
		"layout_polish_summary":     finalSummary,
	})
}

func (h *Handlers) RevertJobLayoutPolish(c *gin.Context) {
	ownerID, _, _, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	jobID := c.Param("id")
	md, preflight, err := h.store.RevertLayoutPolish(ownerID, jobID)
	if err != nil {
		switch {
		case errors.Is(err, ErrJobNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已过期"})
		case errors.Is(err, ErrJobRunning), errors.Is(err, ErrLayoutPolishInProgress):
			c.JSON(http.StatusConflict, gin.H{"error": "任务或排版优化正在执行中，请稍后再试"})
		case errors.Is(err, ErrNoLayoutSnapshot):
			c.JSON(http.StatusBadRequest, gin.H{"error": "当前任务尚未执行 AI 排版优化，无需撤销"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		}
		return
	}

	commonAudit.SetAuditContext(
		c,
		config.ModuleKey,
		"revert_layout_polish",
		commonModels.AuditLevelP2,
		fmt.Sprintf("撤销 AI 排版优化: %s", jobID),
		"job",
		jobID,
		jobID,
		nil,
		nil,
	)
	c.JSON(http.StatusOK, gin.H{
		"markdown":                  md,
		"preflight":                 preflight,
		"applied_ops":               0,
		"layout_polished":           false,
		"layout_polish_applied_ops": 0,
		"layout_polish_summary":     "",
	})
}

func (h *Handlers) ExportJob(c *gin.Context) {
	ownerID, _, _, ok := requireOwnerContext(c)
	if !ok {
		return
	}
	split := c.Query("split") == "true"
	bundle := c.Query("bundle") == "true"

	if bundle {
		filename, md, assets, err := h.store.SnapshotBundleExport(ownerID, c.Param("id"))
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已过期"})
			return
		}
		base := strings.TrimSuffix(filename, filepath.Ext(filename))
		if base == "" {
			base = "converted"
		}

		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		if split {
			chunks := mdpolish.SplitByH2(md, filename, h.cfg.Convert.RefDocMaxBytes)
			for _, ch := range chunks {
				if err := writeZipFile(zw, ch.Filename, []byte(ch.Content)); err != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"error": "写入 ZIP 失败"})
					return
				}
			}
		} else {
			if err := writeZipFile(zw, sanitizeHeaderFilename(base)+".md", []byte(md)); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "写入 ZIP 失败"})
				return
			}
		}

		for _, asset := range assets {
			data, readErr := os.ReadFile(asset.DiskPath)
			if readErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "读取原图附件失败: " + readErr.Error()})
				return
			}
			if err := writeZipFile(zw, asset.ArchivePath, data); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "写入原图附件至 ZIP 失败"})
				return
			}
		}

		if err := zw.Close(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "关闭 ZIP 失败"})
			return
		}

		suffix := "-bundle.zip"
		if split {
			suffix = "-split-bundle.zip"
		}
		setDownloadHeaders(c, base+suffix)
		c.Data(http.StatusOK, "application/zip", buf.Bytes())
		return
	}

	filename, md, err := h.store.SnapshotExport(ownerID, c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已过期"})
		return
	}
	base := strings.TrimSuffix(filename, filepath.Ext(filename))
	if base == "" {
		base = "converted"
	}

	if split {
		chunks := mdpolish.SplitByH2(md, filename, h.cfg.Convert.RefDocMaxBytes)
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for _, ch := range chunks {
			if err := writeZipFile(zw, ch.Filename, []byte(ch.Content)); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "写入 ZIP 失败"})
				return
			}
		}
		if err := zw.Close(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "关闭 ZIP 失败"})
			return
		}
		setDownloadHeaders(c, base+"-split.zip")
		c.Data(http.StatusOK, "application/zip", buf.Bytes())
		return
	}

	setDownloadHeaders(c, base+".md")
	c.Data(http.StatusOK, "text/markdown; charset=utf-8", []byte(md))
}

func setDownloadHeaders(c *gin.Context, filename string) {
	clean := sanitizeHeaderFilename(filename)
	if clean == "" {
		clean = "converted.md"
	}
	ascii := toASCIIFilename(clean)
	c.Header("Cache-Control", "private, no-store")
	c.Header("Access-Control-Expose-Headers", "Content-Disposition")
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, ascii, url.PathEscape(clean)))
}

func toASCIIFilename(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._ ")
	if out == "" {
		ext := filepath.Ext(name)
		if ext == "" {
			ext = ".md"
		}
		return "document" + ext
	}
	return out
}

func writeZipFile(zw *zip.Writer, name string, data []byte) error {
	w, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func parseBoolForm(raw string, def bool) bool {
	if strings.TrimSpace(raw) == "" {
		return def
	}
	v, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return def
	}
	return v
}

func sanitizeHeaderFilename(s string) string {
	s = strings.ReplaceAll(s, `"`, "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, "\r", "")
	return s
}

func formatLogSize(bytes int64) string {
	if bytes < 1024 {
		return fmt.Sprintf("%dB", bytes)
	}
	if bytes < 1024*1024 {
		return fmt.Sprintf("%.1fKB", float64(bytes)/1024)
	}
	return fmt.Sprintf("%.2fMB", float64(bytes)/(1024*1024))
}

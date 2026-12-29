package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"code-markdocx/models"
	"code-markdocx/pkg/imgprep"
	"code-markdocx/pkg/mdpolish"
	"code-markdocx/pkg/vlm"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrOriginalNotFound  = errors.New("原始文档文件缺失或已回收")
	ErrOriginalCorrupted = errors.New("原始文档文件校验失败（内容已损坏）")
)

// 修改解析规则、模型版本或提示词时同步升级，旧版本仍可追溯。
const pipelineVersion = "1"
const partialStatus = "partial"

type libraryShard struct {
	sync.Mutex
	active map[string]*conversionRun
}

type conversionRun struct {
	store       *JobStore
	shard       *libraryShard
	version     models.MarkdocxConversion
	standard    *Job
	partial     bool
	subscribers map[string]struct{}
}

type batchInputs struct {
	images []vlm.ConvertImageInput
	code   []mdpolish.CodePolishTask
	layout []vlm.LayoutPolishInput
}

type registration struct {
	version *models.MarkdocxConversion
	mode    string
	started time.Time
}

func (reg *registration) save(tx *gorm.DB, row *models.MarkdocxJob) error {
	v := reg.version
	row.DocumentID, row.ConversionID = v.DocumentID, v.ID
	now := time.Now()
	doc := models.MarkdocxDocument{ID: v.DocumentID, FileSize: row.FileSize, LastUploadAt: now}
	if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"last_upload_at"})}).Create(&doc).Error; err != nil {
		return err
	}
	u := models.MarkdocxUpload{
		ID: row.ID, DocumentID: v.DocumentID, ConversionID: v.ID, Filename: row.Filename,
		OwnerName: row.OwnerName, OwnerUserID: row.OwnerUserID, Mode: reg.mode, CreatedAt: reg.started,
	}
	switch reg.mode {
	case "hit":
		u.ReadyAt = &now
	case "joined":
	default:
		if err := tx.Create(v).Error; err != nil {
			return err
		}
	}
	return tx.Create(&u).Error
}

func (h *Handlers) fingerprint(id string, opts JobOptions, glossary string) string {
	c, m := h.cfg.Convert, h.cfg.VLM
	// 只摘要参与生成的参数，排除密钥、限流、文件名和用户身份。
	params := []any{pipelineVersion, id, opts, glossary, c.MinImagePx, c.MaxImageDim, c.DedupeLogoThreshold, imgprep.DetectSoffice(c.SofficePath),
		m.IsConfigured() && h.vlmClient != nil, m.BaseURL, m.Model, fmt.Sprint(m.Temperature), m.MaxTokens, m.ExtraSystemPrompt}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(mustMarshalJSON(params))))
}

func (s *JobStore) originalPath(id string) string {
	return filepath.Join(s.dataDir, "documents", id[:2], id+".docx")
}

// ReadOriginal safely validates a document SHA-256 ID, reads the persisted original .docx,
// and verifies its digest before returning the bytes.
func (s *JobStore) ReadOriginal(docID string) ([]byte, error) {
	id := strings.TrimSpace(docID)
	if len(id) != 64 || strings.ToLower(id) != id {
		return nil, ErrOriginalNotFound
	}
	if _, err := hex.DecodeString(id); err != nil {
		return nil, ErrOriginalNotFound
	}
	data, err := os.ReadFile(s.originalPath(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrOriginalNotFound
		}
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != id {
		return nil, ErrOriginalCorrupted
	}
	return data, nil
}

func (h *Handlers) submitReconvert(c *gin.Context, docID string, opts JobOptions, glossary, filename string) (*JobDetail, string, string, bool) {
	ownerID, ownerName, ownerEmail, ok := requireOwnerContext(c)
	if !ok {
		return nil, "", "", false
	}
	docxBytes, err := h.store.ReadOriginal(docID)
	if err != nil {
		switch {
		case errors.Is(err, ErrOriginalNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		case errors.Is(err, ErrOriginalCorrupted):
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		default:
			log.Printf("读取原始文档失败 doc=%s: %v", docID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "读取原始文档失败"})
		}
		return nil, "", "", false
	}

	safeName := filepath.Base(strings.TrimSpace(filename))
	if safeName == "" || safeName == "." || safeName == ".." {
		safeName = docID[:12] + ".docx"
	}

	jobID := uuid.NewString()
	operator := formatOperatorDisplay(ownerID, ownerName, ownerEmail)
	user := &Job{
		ID: jobID, OwnerUserID: ownerID, OwnerName: ownerName, OwnerEmail: ownerEmail,
		Filename: safeName, FileSize: int64(len(docxBytes)), Operator: operator,
		Options: opts, GlossaryHints: strings.TrimSpace(glossary),
	}
	if err := h.submit(docxBytes, user, true); err != nil {
		switch {
		case errors.Is(err, errParseDocument):
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		case errors.Is(err, ErrTooManyJobs), errors.Is(err, ErrTooManyUserRunningJobs), errors.Is(err, ErrUserQuotaExceeded), errors.Is(err, ErrStorageQuotaExceeded):
			c.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
		default:
			log.Printf("重新转换任务创建失败 doc=%s job=%s: %v", docID, jobID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "创建重新转换任务失败"})
		}
		return nil, "", "", false
	}

	detail, err := h.store.GetDetail(ownerID, jobID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return nil, "", "", false
	}
	var upload models.MarkdocxUpload
	if err := h.store.db.Select("conversion_id, mode").Where("id = ?", jobID).Limit(1).Find(&upload).Error; err != nil {
		log.Printf("查询重转登记记录失败 job=%s: %v", jobID, err)
	}
	running, _, pending := h.store.LoadStats()
	log.Printf("[code-markdocx] 重新转换: doc=%s job=%s conv=%s mode=%s user=%s ip=%s file=%q size=%s images=%d(待VLM:%d) | 服务器负载: running_jobs=%d/%d, pending_vlm_images=%d",
		docID, jobID, upload.ConversionID, upload.Mode, operator, c.ClientIP(), safeName, formatLogSize(user.FileSize), len(detail.Images),
		detail.Preflight.ImageStats.Pending, running, h.store.maxRunningJobs, pending)
	return detail, upload.ConversionID, upload.Mode, true
}

func (s *JobStore) versionDir(id string) string {
	return filepath.Join(s.dataDir, "conversions", id)
}

func removeResource(path string) {
	if err := os.RemoveAll(path); err != nil {
		log.Printf("清理资源失败 %s: %v", path, err)
	}
}

func verifyFile(path, digest string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		return errors.New("文件校验失败")
	}
	return nil
}

// 原件先写入同目录临时文件，再原子发布。缺失或损坏时用本次上传修复。
func persistOriginal(path string, data []byte, id string) (bool, error) {
	if err := verifyFile(path, id); err == nil {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return false, err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".docx-*")
	if err != nil {
		return false, err
	}
	defer removeResource(f.Name())
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return false, err
	}
	return true, os.Rename(f.Name(), path)
}

func (s *JobStore) workspace(base, user *Job, reg *registration) error {
	// 标准副本仅在持有原件锁时读取。AddJob 将状态和 IR 独立序列化。
	j := *base
	j.ID, j.OwnerUserID, j.OwnerName, j.OwnerEmail = user.ID, user.OwnerUserID, user.OwnerName, user.OwnerEmail
	j.Filename, j.FileSize, j.GlossaryHints, j.Operator = user.Filename, user.FileSize, user.GlossaryHints, user.Operator
	dir, err := s.CreateJobDir(j.ID)
	if err != nil {
		return err
	}
	j.WorkDir = dir
	success := false
	defer func() {
		if !success {
			removeResource(dir)
		}
	}()
	j.ImageFiles = make(map[string]ImageFileMeta, len(base.ImageFiles))
	for id, meta := range base.ImageFiles {
		path := filepath.Join(dir, "images", filepath.Base(meta.Path))
		if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
			return err
		}
		if err := os.Link(filepath.Join(s.versionDir(reg.version.ID), meta.Path), path); err != nil {
			return err
		}
		j.ImageFiles[id] = ImageFileMeta{Path: path, ContentType: meta.ContentType}
	}
	if err := s.addJob(&j, reg); err != nil {
		return err
	}
	success = true
	return nil
}

func (h *Handlers) submit(data []byte, user *Job, force bool) error {
	started := time.Now()
	digest := sha256.Sum256(data)
	id := fmt.Sprintf("%x", digest)
	s := h.store
	shard := &s.library[digest[0]]
	shard.Lock()
	defer shard.Unlock()
	key := h.fingerprint(id, user.Options, user.GlossaryHints)
	if run := shard.active[key]; run != nil {
		if err := s.workspace(run.standard, user, &registration{&run.version, "joined", started}); err != nil {
			return err
		}
		run.subscribers[user.ID] = struct{}{}
		return nil
	}

	var version models.MarkdocxConversion
	if !force {
		err := s.db.Where("document_id = ? AND fingerprint = ? AND status = ?", id, key, JobDone).Order("created_at DESC").Limit(1).Find(&version).Error
		if err != nil {
			return err
		}
		if version.ID != "" {
			cached, err := s.loadStandard(version, true)
			if err == nil {
				if _, err := persistOriginal(s.originalPath(id), data, id); err != nil {
					return err
				}
				return s.workspace(cached, user, &registration{&version, "hit", started})
			}
			log.Printf("标准版本缺损，重新转换 %s: %v", version.ID, err)
			if err := s.db.Model(&version).Update("status", JobFailed).Error; err != nil {
				return err
			}
		}
	}

	version = models.MarkdocxConversion{
		ID: uuid.NewString(), DocumentID: id, Fingerprint: key, PipelineVersion: pipelineVersion, Model: h.cfg.VLM.Model,
		OptionsJSON: mustMarshalJSON(user.Options), CreatedAt: started, Status: string(JobRunning),
	}
	dir := s.versionDir(version.ID)
	accepted := false
	defer func() {
		if !accepted {
			removeResource(dir)
		}
	}()
	base, inputs, partial, err := h.prepare(data, user.Options, user.GlossaryHints, dir)
	if err != nil {
		return err
	}
	run := &conversionRun{store: s, shard: shard, version: version, standard: base, partial: partial,
		subscribers: map[string]struct{}{user.ID: {}}}
	if base.Status == JobDone {
		if err := run.snapshot(); err != nil {
			return err
		}
	}
	mode := "new"
	if force {
		mode = "forced"
	}
	path := s.originalPath(id)
	wrote, err := persistOriginal(path, data, id)
	if err != nil {
		return err
	}
	if err := s.workspace(base, user, &registration{&run.version, mode, started}); err != nil {
		if wrote {
			var n int64
			if check := s.db.Model(&models.MarkdocxDocument{}).Where("id = ?", id).Count(&n).Error; check == nil && n == 0 {
				removeResource(path)
			}
		}
		return err
	}
	accepted = true
	if base.Status == JobRunning {
		if shard.active == nil {
			shard.active = make(map[string]*conversionRun)
		}
		shard.active[key] = run
		ctx, cancel := context.WithCancel(context.Background())
		s.registerCancel(version.ID, cancel)
		s.conversions.Add(1)
		go func() {
			defer s.conversions.Done()
			defer cancel()
			defer s.unregisterCancel(version.ID)
			h.runBatchVLM(ctx, run, inputs)
		}()
	}
	return nil
}

// 标准结果始终由独立的系统状态生成，不从可编辑的个人任务回读。
func (run *conversionRun) snapshot() error {
	j := run.standard
	run.store.reassembleJob(j)
	v := &run.version
	size, err := writeGzipJSONAtomic(filepath.Join(run.store.versionDir(v.ID), "result.json.gz"), j)
	if err != nil {
		return err
	}
	for _, meta := range j.ImageFiles {
		info, err := os.Stat(filepath.Join(run.store.versionDir(v.ID), meta.Path))
		if err != nil {
			return err
		}
		size += info.Size()
	}
	v.StorageBytes = size
	v.Status = string(JobDone)
	if run.partial {
		v.Status = partialStatus
	}
	now := time.Now()
	v.FinishedAt = &now
	return nil
}

func (s *JobStore) loadStandard(v models.MarkdocxConversion, verifyImages bool) (*Job, error) {
	dir := s.versionDir(v.ID)
	var j Job
	if err := readGzipJSON(filepath.Join(dir, "result.json.gz"), &j); err != nil {
		return nil, err
	}
	if j.Doc == nil || j.Status != JobDone || len(j.Images) != len(j.ImageOrder) {
		return nil, errors.New("无效标准版本")
	}
	for _, id := range j.ImageOrder {
		st := j.Images[id]
		_, exists := j.ImageFiles[id]
		if st == nil || exists != st.HasImageFile {
			return nil, errors.New("缺少图片状态")
		}
	}
	for id, meta := range j.ImageFiles {
		st := j.Images[id]
		if st == nil || !st.HasImageFile || !filepath.IsLocal(meta.Path) || meta.Path != filepath.Join("images", filepath.Base(st.AssetFilename)) || filepath.Dir(meta.Path) != "images" {
			return nil, errors.New("无效图片路径")
		}
		if verifyImages {
			if err := verifyFile(filepath.Join(dir, meta.Path), meta.Digest); err != nil {
				return nil, err
			}
		}
	}
	return &j, nil
}

// delta 独立应用于标准结果和订阅任务，保留用户在转换期间对其他图片的修改。
func (run *conversionRun) update(docChanged, degraded bool, delta func(*Job)) {
	run.shard.Lock()
	defer run.shard.Unlock()
	run.partial = run.partial || degraded
	delta(run.standard)
	run.syncJobs(docChanged, delta)
}

func (run *conversionRun) syncJobs(docChanged bool, delta func(*Job)) {
	s := run.store
	for id := range run.subscribers {
		if err := s.MutateJobSystem(id, docChanged, delta); err != nil {
			delete(run.subscribers, id)
			if errors.Is(err, ErrJobNotFound) {
				continue
			}
			log.Printf("同步转换进度失败 job=%s: %v", id, err)
			if fail := s.db.Model(&models.MarkdocxJob{}).Where("id = ?", id).Updates(map[string]any{"status": JobFailed, "error": "同步转换结果失败"}).Error; fail != nil {
				log.Printf("任务状态写入失败: %v", fail)
			}
		}
	}
}

func (run *conversionRun) finish(ctx context.Context) {
	run.shard.Lock()
	defer run.shard.Unlock()
	v := &run.version
	defer delete(run.shard.active, v.Fingerprint)
	j := run.standard
	j.Status = JobDone
	err := ctx.Err()
	if err == nil {
		err = run.snapshot()
	}
	if err == nil {
		err = run.store.db.Model(v).Updates(map[string]any{"status": v.Status, "storage_bytes": v.StorageBytes, "finished_at": v.FinishedAt}).Error
	}
	if err != nil {
		log.Printf("标准转换中断 version=%s: %v", v.ID, err)
		j.Status, j.Error = JobFailed, "转换中断或保存失败"
		if fail := run.store.db.Model(v).Updates(map[string]any{"status": JobFailed, "finished_at": time.Now()}).Error; fail != nil {
			log.Printf("记录中断失败: %v", fail)
		}
	}
	run.syncJobs(false, func(job *Job) { job.Status, job.Error = j.Status, j.Error })
	log.Printf("[code-markdocx] 转换完成: version=%s status=%s elapsed=%s", v.ID, j.Status, time.Since(v.CreatedAt).Round(time.Millisecond))
}

func (s *JobStore) reapLibrary(now time.Time) error {
	cutoff := now.AddDate(0, 0, -s.assetRetentionDays)
	var ids []string
	if err := s.db.Model(&models.MarkdocxDocument{}).Where("last_upload_at < ?", cutoff).Pluck("id", &ids).Error; err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.reapDocument(id, cutoff); err != nil {
			return err
		}
	}
	return nil
}

func (s *JobStore) reapDocument(id string, cutoff time.Time) error {
	digest, err := hex.DecodeString(id)
	if err != nil || len(digest) != 32 {
		return errors.New("无效文档摘要")
	}
	shard := &s.library[digest[0]]
	shard.Lock()
	defer shard.Unlock()
	var versions []string
	return s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Where("id = ? AND last_upload_at < ?", id, cutoff).
			Where("NOT EXISTS (?)", tx.Model(&models.MarkdocxJob{}).Select("1").Where("document_id = ?", id)).
			Where("NOT EXISTS (?)", tx.Model(&models.MarkdocxConversion{}).Select("1").Where("document_id = ? AND status = ?", id, JobRunning)).
			Delete(&models.MarkdocxDocument{})
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		if err := tx.Model(&models.MarkdocxConversion{}).Where("document_id = ?", id).Pluck("id", &versions).Error; err != nil {
			return err
		}
		if err := tx.Where("document_id = ?", id).Delete(&models.MarkdocxUpload{}).Error; err != nil {
			return err
		}
		if err := tx.Where("document_id = ?", id).Delete(&models.MarkdocxConversion{}).Error; err != nil {
			return err
		}
		// 文件清理失败则保留索引，供下一轮重试。清理前已排除所有活动引用。
		for _, v := range versions {
			if err := validateJobID(v); err != nil {
				return err
			}
			if err := os.RemoveAll(s.versionDir(v)); err != nil {
				return err
			}
		}
		if err := os.Remove(s.originalPath(id)); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	})
}

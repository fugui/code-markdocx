package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"code-common/backend/testdb"
	"code-markdocx/models"
	"code-markdocx/pkg/docxparser"
	"code-markdocx/pkg/mdpolish"
	"code-markdocx/pkg/vlm"
)

func newTestDocIR(imgID string) *docxparser.DocumentIR {
	return &docxparser.DocumentIR{
		Title: "架构文档",
		Blocks: []docxparser.Block{
			{Kind: docxparser.BlockHeading, Level: 1, Text: "1. 系统总览"},
			{Kind: docxparser.BlockParagraph, Text: "系统采用分层架构设计。"},
			{Kind: docxparser.BlockImage, ImageID: imgID},
		},
		Images: []*docxparser.ImageAsset{
			{
				ID:           imgID,
				OrigFilename: "arch.png",
				ContentType:  "image/png",
				Ext:          ".png",
				SectionPath:  "1. 系统总览",
				Caption:      "图 1 系统总览",
				Width:        640,
				Height:       480,
			},
		},
		NoiseStats: docxparser.NoiseStats{
			StrippedTOCBlocks:      1,
			StrippedRevisionTables: 1,
		},
	}
}

func seedTestJob(t *testing.T, store *JobStore, ownerID uint, jobID, filename string, status JobStatus) {
	t.Helper()
	workDir, err := store.CreateJobDir(jobID)
	if err != nil {
		t.Fatalf("CreateJobDir: %v", err)
	}
	imgDir := filepath.Join(workDir, "images")
	if err := os.MkdirAll(imgDir, 0750); err != nil {
		t.Fatalf("mkdir images: %v", err)
	}
	imgPath := filepath.Join(imgDir, "img-001.png")
	if err := os.WriteFile(imgPath, []byte("fake-png-bytes-123456"), 0640); err != nil {
		t.Fatalf("write img: %v", err)
	}

	doc := newTestDocIR("img-001")
	job := &Job{
		ID:          jobID,
		OwnerUserID: ownerID,
		OwnerName:   "User",
		OwnerEmail:  "user@example.com",
		Operator:    "User",
		Filename:    filename,
		FileSize:    2048,
		Options: JobOptions{
			StripTOC:           true,
			StripRevisionTable: true,
		},
		Status:     status,
		WorkDir:    workDir,
		Doc:        doc,
		ImageOrder: []string{"img-001"},
		Images: map[string]*mdpolish.ImageState{
			"img-001": {
				ImageID:       "img-001",
				OrigFilename:  "arch.png",
				SectionPath:   "1. 系统总览",
				Caption:       "图 1 系统总览",
				Status:        mdpolish.StatusDone,
				AssetFilename: "img-001.png",
				HasImageFile:  true,
				Category:      vlm.CategoryUMLDiagram,
				DiagramType:   vlm.DiagramFlowchart,
				MermaidCode:   "flowchart LR\n  A-->B",
				Summary:       "初始流程图",
				Confidence:    vlm.ConfidenceHigh,
			},
		},
		ImageFiles: map[string]ImageFileMeta{
			"img-001": {
				Path:        imgPath,
				ContentType: "image/png",
			},
		},
		ProgressDone:  1,
		ProgressTotal: 1,
	}
	if status == JobRunning {
		_, cancel := context.WithCancel(context.Background())
		job.Cancel = cancel
		job.ProgressDone = 0
	}
	if err := store.AddJob(job); err != nil {
		t.Fatalf("AddJob: %v", err)
	}
}

func TestPersistentStoreRestartRecoveryAndLayoutRevert(t *testing.T) {
	db := testdb.SetupIsolatedDB(t, "markdocx", models.AllOwnModels()...)
	dataDir := t.TempDir()

	opts := StoreOptions{
		DataDir:             dataDir,
		RetentionDays:       30,
		ReapIntervalMinutes: 60,
		MaxRunningJobs:      10,
		MaxRunningPerUser:   3,
		MaxJobsPerUser:      100,
		MaxStorageMBPerUser: 500,
		RefDocMaxBytes:      524288,
	}

	store1, err := NewJobStore(db, opts)
	if err != nil {
		t.Fatalf("NewJobStore #1: %v", err)
	}

	seedTestJob(t, store1, 101, "job-persist-1", "系统架构.docx", JobDone)

	// 修改单图内容
	_, mdAfterPatch, _, err := store1.UpdateImage(101, "job-persist-1", "img-001", func(st *mdpolish.ImageState) {
		st.MermaidCode = "flowchart TD\n  Client-->Gateway"
		st.Summary = "更新后的网关流"
	})
	if err != nil {
		t.Fatalf("UpdateImage: %v", err)
	}
	if !strings.Contains(mdAfterPatch, "Client-->Gateway") {
		t.Fatalf("expected updated mermaid in markdown, got: %s", mdAfterPatch)
	}

	// 执行 AI 排版优化并保存撤销快照
	docSnap, _, err := store1.BeginLayoutPolish(101, "job-persist-1")
	if err != nil {
		t.Fatalf("BeginLayoutPolish: %v", err)
	}
	if docSnap == nil || len(docSnap.Blocks) < 2 {
		t.Fatalf("unexpected doc snapshot")
	}
	polishOps := []vlm.LayoutPolishOp{
		{
			Op:    vlm.LayoutOpSetHeading,
			Block: 1,
			Level: 2,
		},
	}
	mdPolished, _, applied, totalApplied, polished, summary, err := store1.FinishLayoutPolish(
		101, "job-persist-1", polishOps, "提升 1 个二级标题",
	)
	if err != nil {
		t.Fatalf("FinishLayoutPolish: %v", err)
	}
	if !polished || applied != 1 || totalApplied != 1 || summary == "" {
		t.Fatalf("unexpected polish state: applied=%d total=%d polished=%v summary=%q", applied, totalApplied, polished, summary)
	}
	if !strings.Contains(mdPolished, "## 系统采用分层架构设计。") {
		t.Fatalf("expected promoted heading in markdown, got:\n%s", mdPolished)
	}

	// 关闭 store1（绝不可删除已持久化文件）
	store1.Close()

	// 重建 store2 模拟进程重启
	store2, err := NewJobStore(db, opts)
	if err != nil {
		t.Fatalf("NewJobStore #2: %v", err)
	}
	defer store2.Close()

	detail, err := store2.GetDetail(101, "job-persist-1")
	if err != nil {
		t.Fatalf("GetDetail after restart: %v", err)
	}
	if !detail.LayoutPolished || !strings.Contains(detail.Markdown, "Client-->Gateway") {
		t.Fatalf("persisted detail mismatch after restart: %+v", detail)
	}

	meta, err := store2.GetImageFile(101, "job-persist-1", "img-001")
	if err != nil {
		t.Fatalf("GetImageFile after restart: %v", err)
	}
	imgBytes, err := os.ReadFile(meta.Path)
	if err != nil || string(imgBytes) != "fake-png-bytes-123456" {
		t.Fatalf("persisted image file missing or corrupted: err=%v", err)
	}

	// 重启后仍可执行 AI 排版撤销
	revertedMD, _, err := store2.RevertLayoutPolish(101, "job-persist-1")
	if err != nil {
		t.Fatalf("RevertLayoutPolish after restart: %v", err)
	}
	if strings.Contains(revertedMD, "## 系统采用分层架构设计。") {
		t.Fatalf("expected reverted paragraph instead of heading, got:\n%s", revertedMD)
	}
}

func TestPersistentStoreRecoverInterruptedRunningJobs(t *testing.T) {
	db := testdb.SetupIsolatedDB(t, "markdocx", models.AllOwnModels()...)
	dataDir := t.TempDir()
	opts := StoreOptions{
		DataDir:        dataDir,
		RetentionDays:  30,
		RefDocMaxBytes: 524288,
	}

	store1, err := NewJobStore(db, opts)
	if err != nil {
		t.Fatalf("NewJobStore #1: %v", err)
	}
	seedTestJob(t, store1, 101, "job-running-crash", "中断测试.docx", JobRunning)

	// 模拟进程非正常退出或重启（直接构造新 store2 验证启动自愈）
	store2, err := NewJobStore(db, opts)
	if err != nil {
		t.Fatalf("NewJobStore #2: %v", err)
	}
	defer store2.Close()
	store1.Close()

	detail, err := store2.GetDetail(101, "job-running-crash")
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	if detail.Status != JobFailed || !strings.Contains(detail.Error, "中断") {
		t.Fatalf("expected interrupted running job recovered to failed, got status=%s err=%q", detail.Status, detail.Error)
	}
}

func TestPersistentStoreOwnerIsolation(t *testing.T) {
	db := testdb.SetupIsolatedDB(t, "markdocx", models.AllOwnModels()...)
	store, err := NewJobStore(db, StoreOptions{
		DataDir:        t.TempDir(),
		RetentionDays:  30,
		RefDocMaxBytes: 524288,
	})
	if err != nil {
		t.Fatalf("NewJobStore: %v", err)
	}
	defer store.Close()

	seedTestJob(t, store, 101, "job-owner-a", "机密架构.docx", JobDone)

	// 用户 202 列表应为空
	res202, err := store.ListJobs(202, ListJobsQuery{})
	if err != nil {
		t.Fatalf("ListJobs(202): %v", err)
	}
	if res202.Total != 0 || len(res202.Jobs) != 0 {
		t.Fatalf("expected 0 jobs for user 202, got %d", res202.Total)
	}

	if _, err := store.GetDetail(202, "job-owner-a"); err != ErrJobNotFound {
		t.Fatalf("expected ErrJobNotFound for GetDetail, got %v", err)
	}
	if _, err := store.GetImageFile(202, "job-owner-a", "img-001"); err != ErrJobNotFound {
		t.Fatalf("expected ErrJobNotFound for GetImageFile, got %v", err)
	}
	if _, _, _, err := store.UpdateImage(202, "job-owner-a", "img-001", func(st *mdpolish.ImageState) {}); err != ErrJobNotFound {
		t.Fatalf("expected ErrJobNotFound for UpdateImage, got %v", err)
	}
	if _, _, _, _, err := store.UpdateImagesBatch(202, "job-owner-a", func(job *Job) int { return 0 }); err != ErrJobNotFound {
		t.Fatalf("expected ErrJobNotFound for UpdateImagesBatch, got %v", err)
	}
	if _, _, err := store.BeginLayoutPolish(202, "job-owner-a"); err != ErrJobNotFound {
		t.Fatalf("expected ErrJobNotFound for BeginLayoutPolish, got %v", err)
	}
	if _, _, err := store.RevertLayoutPolish(202, "job-owner-a"); err != ErrJobNotFound {
		t.Fatalf("expected ErrJobNotFound for RevertLayoutPolish, got %v", err)
	}
	if _, _, _, err := store.SnapshotImageForRetry(202, "job-owner-a", "img-001"); err != ErrJobNotFound {
		t.Fatalf("expected ErrJobNotFound for SnapshotImageForRetry, got %v", err)
	}
	if _, _, err := store.SnapshotExport(202, "job-owner-a"); err != ErrJobNotFound {
		t.Fatalf("expected ErrJobNotFound for SnapshotExport, got %v", err)
	}
	if _, _, _, err := store.SnapshotBundleExport(202, "job-owner-a"); err != ErrJobNotFound {
		t.Fatalf("expected ErrJobNotFound for SnapshotBundleExport, got %v", err)
	}
	if _, err := store.ExtendRetention(202, "job-owner-a", 30); err != ErrJobNotFound {
		t.Fatalf("expected ErrJobNotFound for ExtendRetention, got %v", err)
	}
	if err := store.DeleteJob(202, "job-owner-a"); err != ErrJobNotFound {
		t.Fatalf("expected ErrJobNotFound for DeleteJob, got %v", err)
	}

	// 确认属主 101 依然可读
	if detail, err := store.GetDetail(101, "job-owner-a"); err != nil || detail.Filename != "机密架构.docx" {
		t.Fatalf("owner 101 should still access job: detail=%v err=%v", detail, err)
	}
}

func TestPersistentStoreTTL30DaysAndReapExpired(t *testing.T) {
	db := testdb.SetupIsolatedDB(t, "markdocx", models.AllOwnModels()...)
	dataDir := t.TempDir()
	store, err := NewJobStore(db, StoreOptions{
		DataDir:        dataDir,
		RetentionDays:  30,
		RefDocMaxBytes: 524288,
	})
	if err != nil {
		t.Fatalf("NewJobStore: %v", err)
	}
	defer store.Close()

	seedTestJob(t, store, 101, "job-fresh", "新文档.docx", JobDone)
	seedTestJob(t, store, 101, "job-expired", "旧文档.docx", JobDone)
	seedTestJob(t, store, 101, "job-running-old", "运行中旧文档.docx", JobRunning)

	fresh, err := store.GetDetail(101, "job-fresh")
	if err != nil {
		t.Fatalf("GetDetail fresh: %v", err)
	}
	diffDays := fresh.ExpiresAt.Sub(fresh.CreatedAt).Hours() / 24
	if diffDays < 29.5 || diffDays > 30.5 {
		t.Fatalf("expected default retention ~30 days, got %.2f days", diffDays)
	}

	past := time.Now().Add(-1 * time.Hour)
	if err := db.Model(&models.MarkdocxJob{}).Where("id IN ?", []string{"job-expired", "job-running-old"}).Update("expires_at", past).Error; err != nil {
		t.Fatalf("update expires_at: %v", err)
	}

	reaped, err := store.ReapExpiredOnce(time.Now())
	if err != nil {
		t.Fatalf("ReapExpiredOnce: %v", err)
	}
	if reaped != 1 {
		t.Fatalf("expected 1 reaped job, got %d", reaped)
	}

	if _, err := store.GetDetail(101, "job-expired"); err != ErrJobNotFound {
		t.Fatalf("expected expired job deleted, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "jobs", "job-expired")); !os.IsNotExist(err) {
		t.Fatalf("expected expired job dir removed from disk, stat err=%v", err)
	}
	if _, err := store.GetDetail(101, "job-running-old"); err != nil {
		t.Fatalf("running job should not be reaped while active, got %v", err)
	}
	if _, err := store.GetDetail(101, "job-fresh"); err != nil {
		t.Fatalf("fresh job should remain intact, got %v", err)
	}
}

func TestPersistentStorePerUserQuotaAndPaginationSearch(t *testing.T) {
	db := testdb.SetupIsolatedDB(t, "markdocx", models.AllOwnModels()...)
	store, err := NewJobStore(db, StoreOptions{
		DataDir:             t.TempDir(),
		RetentionDays:       30,
		MaxRunningJobs:      10,
		MaxRunningPerUser:   2,
		MaxJobsPerUser:      2,
		MaxStorageMBPerUser: 100,
		RefDocMaxBytes:      524288,
	})
	if err != nil {
		t.Fatalf("NewJobStore: %v", err)
	}
	defer store.Close()

	seedTestJob(t, store, 101, "job-u1-1", "订单服务设计.docx", JobDone)
	seedTestJob(t, store, 101, "job-u1-2", "支付网关架构.docx", JobFailed)

	// 用户 101 超出 max_jobs_per_user=2
	workDir3, _ := store.CreateJobDir("job-u1-3")
	err = store.AddJob(&Job{
		ID:          "job-u1-3",
		OwnerUserID: 101,
		Filename:    "超限文档.docx",
		Status:      JobDone,
		WorkDir:     workDir3,
		Doc:         newTestDocIR("img-001"),
	})
	if err != ErrUserQuotaExceeded {
		t.Fatalf("expected ErrUserQuotaExceeded for user 101, got %v", err)
	}

	// 用户 202 不受用户 101 配额影响，可正常创建
	seedTestJob(t, store, 202, "job-u2-1", "用户202文档.docx", JobDone)

	// 测试分页、搜索、状态筛选与配额返回
	resAll, err := store.ListJobs(101, ListJobsQuery{Page: 1, PageSize: 15})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if resAll.Total != 2 || resAll.Quota.UsedJobs != 2 || resAll.Quota.MaxJobs != 2 || resAll.Quota.RetentionDays != 30 {
		t.Fatalf("unexpected ListJobs result: %+v", resAll)
	}

	resSearch, err := store.ListJobs(101, ListJobsQuery{Keyword: "支付", Status: string(JobFailed)})
	if err != nil {
		t.Fatalf("ListJobs search: %v", err)
	}
	if resSearch.Total != 1 || len(resSearch.Jobs) != 1 || resSearch.Jobs[0].ID != "job-u1-2" {
		t.Fatalf("unexpected filtered jobs: %+v", resSearch)
	}

	// 测试顺延保留期 30 天
	if err := db.Model(&models.MarkdocxJob{}).Where("id = ?", "job-u1-1").Update("expires_at", time.Now().Add(24*time.Hour)).Error; err != nil {
		t.Fatalf("backdate expires_at: %v", err)
	}
	newExp, err := store.ExtendRetention(101, "job-u1-1", 30)
	if err != nil {
		t.Fatalf("ExtendRetention: %v", err)
	}
	if time.Until(newExp).Hours()/24 < 29.5 {
		t.Fatalf("expected extended expires_at ~30d from now, got %v", newExp)
	}
}

func TestPersistentStoreSafePathBlocksTraversal(t *testing.T) {
	db := testdb.SetupIsolatedDB(t, "markdocx", models.AllOwnModels()...)
	store, err := NewJobStore(db, StoreOptions{
		DataDir:        t.TempDir(),
		RetentionDays:  30,
		RefDocMaxBytes: 524288,
	})
	if err != nil {
		t.Fatalf("NewJobStore: %v", err)
	}
	defer store.Close()

	seedTestJob(t, store, 101, "job-sec-1", "安全测试.docx", JobDone)

	// 人为污染 DB 中的 rel_path 模拟路径穿越
	if err := db.Model(&models.MarkdocxJobImage{}).
		Where("job_id = ? AND image_id = ?", "job-sec-1", "img-001").
		Update("rel_path", "../../etc/passwd").Error; err != nil {
		t.Fatalf("tamper rel_path: %v", err)
	}

	if _, err := store.GetImageFile(101, "job-sec-1", "img-001"); err == nil {
		t.Fatalf("expected path traversal rel_path to be rejected")
	}
}

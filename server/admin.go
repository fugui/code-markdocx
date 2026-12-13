package server

import (
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	commonAuth "code-common/backend/auth"
	"code-markdocx/config"
	"code-markdocx/models"
	"code-markdocx/pkg/mdpolish"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func (h *Handlers) registerAdmin(api *gin.RouterGroup) {
	admin := api.Group("/admin", commonAuth.RequireAdmin(config.AdminRole), func(c *gin.Context) { c.Header("Cache-Control", "private, no-store") })
	admin.GET("/documents", h.documents)
	admin.GET("/documents/:id", h.document)
	admin.GET("/uploads", h.uploads)
	admin.GET("/stats", h.libraryStats)
	admin.GET("/conversions/:id", h.preview)
	admin.GET("/conversions/:id/images/:image", h.preview)
}

type documentSummary struct {
	models.MarkdocxDocument
	Filename string `json:"filename"`
	Uploads  int64  `json:"uploads"`
	Users    int64  `json:"users"`
	Versions int64  `json:"versions"`
}

type uploadSummary struct {
	ID           string     `json:"id"`
	DocumentID   string     `json:"document_id"`
	ConversionID string     `json:"conversion_id"`
	OwnerUserID  uint       `json:"owner_user_id"`
	OwnerName    string     `json:"owner_name"`
	Filename     string     `json:"filename"`
	Mode         string     `json:"mode"`
	Status       string     `json:"status"`
	CreatedAt    time.Time  `json:"created_at"`
	FinishedAt   *time.Time `json:"finished_at"`
}

func adminError(c *gin.Context, err error) {
	log.Printf("查询文档管理信息失败: %v", err)
	c.JSON(http.StatusInternalServerError, gin.H{"error": "读取文档管理信息失败"})
}
func adminNotFound(c *gin.Context) {
	c.JSON(http.StatusNotFound, gin.H{"error": "资源不存在或已回收"})
}

func adminList[T any](c *gin.Context, q *gorm.DB, order string) {
	page, _ := strconv.Atoi(c.Query("page"))
	size, _ := strconv.Atoi(c.Query("page_size"))
	if page < 1 || page > 100000000 {
		page = 1
	}
	if size < 1 {
		size = 25
	}
	size = min(size, 100)
	var total int64
	var items []T
	if err := q.Count(&total).Error; err != nil {
		adminError(c, err)
		return
	}
	if err := q.Order(order).Offset((page - 1) * size).Limit(size).Scan(&items).Error; err != nil {
		adminError(c, err)
		return
	}
	if items == nil {
		items = []T{}
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "total": total})
}

func (h *Handlers) documents(c *gin.Context) {
	q := h.store.db.Table("markdocx_documents d")
	if keyword := strings.TrimSpace(c.Query("q")); keyword != "" {
		pattern := "%" + keyword + "%"
		q = q.Where("d.id ILIKE ? OR EXISTS (SELECT 1 FROM markdocx_uploads WHERE document_id=d.id AND filename ILIKE ?)", pattern, pattern)
	}
	q = q.Select(`d.*,
  (SELECT filename FROM markdocx_uploads WHERE document_id=d.id ORDER BY created_at,id LIMIT 1) AS filename,
  (SELECT count(*) FROM markdocx_uploads WHERE document_id=d.id) AS uploads,
  (SELECT count(DISTINCT owner_user_id) FROM markdocx_uploads WHERE document_id=d.id) AS users,
  (SELECT count(*) FROM markdocx_conversions WHERE document_id=d.id) AS versions`)
	adminList[documentSummary](c, q, "d.last_upload_at DESC, d.id")
}

func (h *Handlers) document(c *gin.Context) {
	var doc models.MarkdocxDocument
	var versions []models.MarkdocxConversion
	db := h.store.db
	if err := db.Where("id = ?", c.Param("id")).Limit(1).Find(&doc).Error; err != nil {
		adminError(c, err)
		return
	}
	if doc.ID == "" {
		adminNotFound(c)
		return
	}
	if err := db.Where("document_id = ?", doc.ID).Order("created_at DESC").Find(&versions).Error; err != nil {
		adminError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"document": doc, "versions": versions})
}

func (h *Handlers) uploads(c *gin.Context) {
	// 旧任务未经哈希，保留原文件名与属主信息，不推断文档身份。
	db := h.store.db
	rows := db.Raw(`SELECT u.id,u.document_id,u.conversion_id,u.owner_user_id,u.owner_name,u.filename,u.mode,v.status,u.created_at,
  coalesce(u.ready_at,v.finished_at) AS finished_at
  FROM markdocx_uploads u JOIN markdocx_conversions v ON v.id=u.conversion_id
  UNION ALL
  SELECT id,document_id,conversion_id,owner_user_id,owner_name,filename,'legacy',status,created_at,NULL
  FROM markdocx_jobs WHERE document_id=''`)
	q := db.Table("(?) AS history", rows)
	if id := c.Query("document_id"); id != "" {
		q = q.Where("document_id = ?", id)
	}
	if keyword := strings.TrimSpace(c.Query("q")); keyword != "" {
		pattern := "%" + keyword + "%"
		q = q.Where("filename ILIKE ? OR owner_name ILIKE ?", pattern, pattern)
	}
	adminList[uploadSummary](c, q, "created_at DESC,id")
}

func (h *Handlers) libraryStats(c *gin.Context) {
	var stats struct {
		Documents     int64 `json:"documents"`
		Uploads       int64 `json:"uploads"`
		Conversions   int64 `json:"conversions"`
		Hits          int64 `json:"hits"`
		Joined        int64 `json:"joined"`
		UploadedBytes int64 `json:"uploaded_bytes"`
		OriginalBytes int64 `json:"original_bytes"`
		ResultBytes   int64 `json:"result_bytes"`
	}
	if err := h.store.db.Raw(`SELECT
  (SELECT count(*) FROM markdocx_documents) AS documents,
  (SELECT coalesce(sum(file_size),0) FROM markdocx_documents) AS original_bytes,
  (SELECT count(*) FROM markdocx_conversions) AS conversions,
  (SELECT coalesce(sum(storage_bytes),0) FROM markdocx_conversions) AS result_bytes,
  count(*) AS uploads, count(*) FILTER (WHERE mode='hit') AS hits,
  count(*) FILTER (WHERE mode='joined') AS joined, coalesce(sum(d.file_size),0) AS uploaded_bytes
  FROM markdocx_uploads u JOIN markdocx_documents d ON d.id=u.document_id`).Scan(&stats).Error; err != nil {
		adminError(c, err)
		return
	}
	c.JSON(http.StatusOK, stats)
}

func (h *Handlers) preview(c *gin.Context) {
	var v models.MarkdocxConversion
	if err := h.store.db.Where("id = ? AND status IN ?", c.Param("id"), []string{string(JobDone), partialStatus}).Limit(1).Find(&v).Error; err != nil {
		adminError(c, err)
		return
	}
	if v.ID == "" {
		adminNotFound(c)
		return
	}
	j, err := h.store.loadStandard(v, false)
	if err != nil {
		adminNotFound(c)
		return
	}
	if id := c.Param("image"); id != "" {
		meta, ok := j.ImageFiles[id]
		if !ok {
			adminNotFound(c)
			return
		}
		path := filepath.Join(h.store.versionDir(v.ID), meta.Path)
		if err := verifyFile(path, meta.Digest); err != nil {
			adminNotFound(c)
			return
		}
		c.Header("Content-Type", meta.ContentType)
		c.Header("X-Content-Type-Options", "nosniff")
		c.File(path)
		return
	}
	images := make([]*mdpolish.ImageState, 0, len(j.ImageOrder))
	for _, id := range j.ImageOrder {
		images = append(images, j.Images[id])
	}
	c.JSON(http.StatusOK, gin.H{"id": v.ID, "markdown": j.Markdown, "images": images})
}

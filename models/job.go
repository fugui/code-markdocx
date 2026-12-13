package models

import (
	"time"
)

// MarkdocxJob 持久化转换任务元数据与最终 Markdown 产物（按 owner_user_id 严格隔离）。
type MarkdocxJob struct {
	DocumentID             string    `gorm:"type:varchar(64);not null;default:'';index"`
	ConversionID           string    `gorm:"type:varchar(64);not null;default:'';index"`
	ID                     string    `gorm:"type:varchar(64);primaryKey"`
	OwnerUserID            uint      `gorm:"not null;index:idx_markdocx_jobs_owner_created"`
	OwnerName              string    `gorm:"type:varchar(128);not null;default:''"`
	OwnerEmail             string    `gorm:"type:varchar(192);not null;default:''"`
	Filename               string    `gorm:"type:varchar(255);not null"`
	FileSize               int64     `gorm:"not null;default:0"`
	GlossaryHints          string    `gorm:"type:text;not null;default:''"`
	OptionsJSON            string    `gorm:"type:text;not null;default:'{}'"`
	Status                 string    `gorm:"type:varchar(32);not null;index"`
	Error                  string    `gorm:"type:text;not null;default:''"`
	ProgressDone           int       `gorm:"not null;default:0"`
	ProgressTotal          int       `gorm:"not null;default:0"`
	NoiseStatsJSON         string    `gorm:"type:text;not null;default:'{}'"`
	FormatStatsJSON        string    `gorm:"type:text;not null;default:'{}'"`
	LayoutPolished         bool      `gorm:"not null;default:false"`
	LayoutPolishAppliedOps int       `gorm:"not null;default:0"`
	LayoutPolishSummary    string    `gorm:"type:text;not null;default:''"`
	HasLayoutSnapshot      bool      `gorm:"not null;default:false"`
	Markdown               string    `gorm:"type:text;not null;default:''"`
	PreflightJSON          string    `gorm:"type:text;not null;default:'{}'"`
	ImageCount             int       `gorm:"not null;default:0"`
	ByteSize               int       `gorm:"not null;default:0"`
	StorageBytes           int64     `gorm:"not null;default:0"`
	ExpiresAt              time.Time `gorm:"not null;index"`
	CreatedAt              time.Time `gorm:"not null;index:idx_markdocx_jobs_owner_created"`
	UpdatedAt              time.Time `gorm:"not null"`
}

func (MarkdocxJob) TableName() string {
	return "markdocx_jobs"
}

// MarkdocxJobImage 持久化单张图片的转译状态与相对磁盘路径。
type MarkdocxJobImage struct {
	ID          uint   `gorm:"primaryKey;autoIncrement"`
	JobID       string `gorm:"type:varchar(64);not null;uniqueIndex:idx_markdocx_job_img"`
	ImageID     string `gorm:"type:varchar(64);not null;uniqueIndex:idx_markdocx_job_img"`
	SeqOrder    int    `gorm:"not null;default:0;index"`
	StateJSON   string `gorm:"type:text;not null;default:'{}'"`
	RelPath     string `gorm:"type:varchar(512);not null;default:''"`
	ContentType string `gorm:"type:varchar(128);not null;default:''"`
	FileSize    int64  `gorm:"not null;default:0"`
}

func (MarkdocxJobImage) TableName() string {
	return "markdocx_job_images"
}

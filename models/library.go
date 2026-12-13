package models

import "time"

// MarkdocxDocument 以原始 DOCX 的 SHA-256 为主键。文件名属于各次上传。
type MarkdocxDocument struct {
	ID           string    `gorm:"type:varchar(64);primaryKey" json:"id"`
	FileSize     int64     `gorm:"not null" json:"file_size"`
	CreatedAt    time.Time `json:"created_at"`
	LastUploadAt time.Time `gorm:"not null;index" json:"last_upload_at"`
}

func (MarkdocxDocument) TableName() string { return "markdocx_documents" }

// MarkdocxConversion 保存标准版本索引。只允许相同指纹同时存在一个运行版本。
type MarkdocxConversion struct {
	ID              string     `gorm:"type:varchar(64);primaryKey" json:"id"`
	DocumentID      string     `gorm:"type:varchar(64);not null;index" json:"document_id"`
	Fingerprint     string     `gorm:"type:varchar(64);not null;index;uniqueIndex:idx_markdocx_active,where:status = 'running'" json:"-"`
	PipelineVersion string     `json:"pipeline_version"`
	Model           string     `json:"model"`
	OptionsJSON     string     `json:"options_json"`
	Status          string     `gorm:"not null;index" json:"status"`
	StorageBytes    int64      `json:"storage_bytes"`
	CreatedAt       time.Time  `json:"created_at"`
	FinishedAt      *time.Time `json:"finished_at"`
}

func (MarkdocxConversion) TableName() string { return "markdocx_conversions" }

// MarkdocxUpload 独立于个人工作副本，随原件回收。
type MarkdocxUpload struct {
	ID           string `gorm:"type:varchar(64);primaryKey"`
	DocumentID   string `gorm:"type:varchar(64);not null;index"`
	ConversionID string `gorm:"type:varchar(64);not null;index"`
	OwnerUserID  uint
	OwnerName    string
	Filename     string
	Mode         string
	CreatedAt    time.Time `gorm:"index"`
	ReadyAt      *time.Time
}

func (MarkdocxUpload) TableName() string { return "markdocx_uploads" }

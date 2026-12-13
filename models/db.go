package models

import (
	"fmt"

	"code-common/backend/gormdb"
	commonModels "code-common/backend/models"
	"code-markdocx/config"

	"gorm.io/gorm"
)

// AllOwnModels 返回本模块全部自有 GORM 模型（统一以 markdocx_ 为表前缀）。
func AllOwnModels() []any {
	return []any{
		&MarkdocxDocument{}, &MarkdocxConversion{}, &MarkdocxUpload{},
		&MarkdocxJob{},
		&MarkdocxJobImage{},
	}
}

// InitDB 连接 PostgreSQL 数据库并执行本模块自有表自动迁移。
// 严禁对共享平台表（users / sys_audit_logs 等）执行任何 DDL 变更。
func InitDB(dbCfg commonModels.DatabaseConfig) (*gorm.DB, error) {
	db, err := gormdb.Connect(dbCfg, gormdb.Options{
		ServiceName: config.ServiceName,
	})
	if err != nil {
		return nil, fmt.Errorf("连接数据库失败: %w", err)
	}
	if err := SetupWithDB(db); err != nil {
		return nil, err
	}
	return db, nil
}

// SetupWithDB 使用外部注入的 *gorm.DB 仅迁移 markdocx_* 自有表结构。
func SetupWithDB(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("数据库连接为空")
	}
	if err := db.AutoMigrate(AllOwnModels()...); err != nil {
		return fmt.Errorf("迁移 markdocx_* 数据表结构失败: %w", err)
	}
	return nil
}

package model

import (
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// StorageCoverage 只标记已完整提取引用的业务文档。旧程序写入、回滚或手动
// 修复会改变原文，因此不能仅凭有一条变更记录就跳过旧引用的核验。
type StorageCoverage struct {
	OwnerType   string `gorm:"size:40;primaryKey"`
	OwnerId     int    `gorm:"primaryKey;autoIncrement:false"`
	Fingerprint string `gorm:"type:char(64)"`
}

func (StorageCoverage) TableName() string { return "storage_coverage" }

// 同一张表的写入和旧数据查询共用字段顺序。生命周期字段若会使投影停止
// 收集输入，则不签发完整标记。数字外键始终另行检查。
func coverageFields(table string) []string {
	switch table {
	case "canvas", "canvas_version", "canvas_workflow":
		return []string{"graph"}
	case "skill", "skill_version":
		return []string{"graph", "example_assets"}
	case "subject", "subject_version":
		return []string{"refs", "looks"}
	case "canvas_timeline":
		return []string{"data"}
	case "generation_task":
		return []string{"inputs", "params"}
	case "generation_batch_item":
		return []string{"inputs", "params", "depends"}
	case "compose_job":
		return []string{"clips"}
	case "media_job":
		return []string{"params"}
	}
	return nil
}

func coverageFingerprint(table string, p *storageProjection, partial bool) string {
	if partial || (p.DeletedAt.Valid && table != "canvas") {
		return ""
	}
	switch table {
	case "generation_task":
		if p.Status == TaskStatusSucceeded {
			return ""
		}
	case "generation_batch_item":
		if p.Status == BatchItemSucceeded || p.Status == BatchItemCancelled || p.Status == BatchItemSkipped {
			return ""
		}
	case "compose_job", "media_job":
		if p.Status == "2" || p.Status == "-1" {
			return ""
		}
	}
	values := map[string]string{"graph": p.Graph, "example_assets": p.ExampleAssets, "refs": p.Refs, "looks": p.Looks, "data": p.Data, "inputs": p.Inputs, "params": p.Params, "depends": p.Depends, "clips": p.Clips}
	hashes := []string{coverageVersion(table)}
	for _, col := range coverageFields(table) {
		hashes = append(hashes, digest(values[col]))
	}
	return digest(strings.Join(hashes, ":"))
}

func syncStorageCoverage(tx *gorm.DB, table string, p *storageProjection, partial bool) error {
	if len(coverageFields(table)) == 0 {
		return nil
	}
	row := StorageCoverage{OwnerType: table, OwnerId: p.Id, Fingerprint: coverageFingerprint(table, p, partial)}
	return tx.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"fingerprint"})}).Create(&row).Error
}

func coverageVersion(table string) string {
	// 旧拼图投影不会拆分逗号分隔输入，不能据旧指纹跳过核验。
	if table == "media_job" {
		return "v2"
	}
	return "v1"
}

// 仅对命中候选 ID 的原文比对覆盖指纹。表名和列名均来自固定白名单。
func uncoveredDocumentSQL(table string) string {
	hashes := []string{"'" + coverageVersion(table) + "'"}
	for _, col := range coverageFields(table) {
		hashes = append(hashes, "SHA2(COALESCE("+table+"."+col+", ''),256)")
	}
	hash := "SHA2(CONCAT_WS(':'," + strings.Join(hashes, ",") + "),256)"
	return "NOT EXISTS (SELECT 1 FROM storage_coverage sc WHERE sc.owner_type = ? AND sc.owner_id = " + table + ".id AND sc.fingerprint = " + hash + ")"
}

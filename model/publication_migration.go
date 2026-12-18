package model

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// PublicationMigrationReport 只输出统计，不导出用户作品、提示词或签名链接。
// 文件登记不等于已核验对象存在。未登记的历史地址仍须保留，不能据此清理文件。
type PublicationMigrationReport struct {
	DryRun                bool `json:"dry_run"`
	Skills                int  `json:"skills"`
	Works                 int  `json:"works"`
	WithoutProcessCanvas  int  `json:"without_process_canvas"`
	OfficialSkills        int  `json:"official_skills_checked"`
	OfficialMissingCover  int  `json:"official_missing_cover"`
	OfficialUnboundCovers int  `json:"official_unbound_covers"`
}

// PublicationMigrationError 仅暴露出错对象，不把 SQL 参数送到终端或报告。
type PublicationMigrationError struct {
	kind  string
	id    int
	cause error
}

func (e *PublicationMigrationError) Error() string {
	return fmt.Sprintf("%s %d 公开内容复核或版本登记失败", e.kind, e.id)
}

func (e *PublicationMigrationError) Unwrap() error { return e.cause }

// MigratePublications 只冻结当前线上内容。写入时在同一事务里锁定候选主行，
// 通过原有发布流程登记版本引用；并发撤审、下架或编辑不能跨过版本检查。
func MigratePublications(db *gorm.DB, apply bool) (PublicationMigrationReport, error) {
	report := PublicationMigrationReport{DryRun: !apply}
	if db == nil || !StorageTrackingEnabled(db) || db.SkipDefaultTransaction || db.Statement.SkipHooks || db.DryRun {
		return report, errors.New("发布迁移须启用事务和文件跟踪")
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := checkOfficialSkills(tx, &report); err != nil {
			return err
		}
		var skills []Skill
		if err := migrationRows(tx, apply).Where("user_id > 0 AND status = ? AND review_status = ? AND COALESCE(published_version_id,0) = 0",
			SkillStatusOn, SkillReviewPublished).Order("id").Find(&skills).Error; err != nil {
			return err
		}
		for i := range skills {
			s := &skills[i]
			if s.Graph != "" && !json.Valid([]byte(s.Graph)) {
				return &PublicationMigrationError{"技能", s.Id, errors.New("无效模板")}
			}
			if apply {
				if err := migrateSkillPublication(tx, s); err != nil {
					return &PublicationMigrationError{"技能", s.Id, err}
				}
			}
			report.Skills++
		}
		var works []Work
		if err := migrationRows(tx, apply).Where("user_id > 0 AND status = ? AND COALESCE(snapshot_id,0) = 0", WorkStatusPublished).
			Order("id").Find(&works).Error; err != nil {
			return err
		}
		for i := range works {
			w := &works[i]
			next := legacyPublicationScope(*w)
			if w.ShowProcess && !next.ShowProcess {
				report.WithoutProcessCanvas++
			}
			if err := migrateWorkPublication(tx, w, &next, apply); err != nil {
				return &PublicationMigrationError{"作品", w.Id, err}
			}
			report.Works++
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: !apply})
	if err != nil {
		return PublicationMigrationReport{DryRun: !apply}, err
	}
	return report, nil
}

func migrationRows(tx *gorm.DB, apply bool) *gorm.DB {
	if apply {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

// 官方内容由运营直接维护，没有用户送审版本。仅核对封面登记，不认领用户文件。
func checkOfficialSkills(tx *gorm.DB, report *PublicationMigrationReport) error {
	var covers []Skill
	if err := tx.Select("cover_url").Where("user_id = ? AND status = ?", SkillUserOfficial, SkillStatusOn).Find(&covers).Error; err != nil {
		return err
	}
	report.OfficialSkills = len(covers)
	for _, s := range covers {
		url := strings.TrimSpace(s.CoverUrl)
		if url == "" {
			report.OfficialMissingCover++
			continue
		}
		var n int64
		if err := tx.Model(&StorageFile{}).Where("url_hash = ? AND state = ?", digest(url), FileReady).Count(&n).Error; err != nil {
			return err
		}
		if n != 1 {
			report.OfficialUnboundCovers++
		}
	}
	return nil
}

func migrateSkillPublication(tx *gorm.DB, s *Skill) error {
	// 只用线上主行，不能加载作者草稿。与重新送审前冻结旧版本的路径保持一致。
	v := skillVersion(s, "legacy", nil)
	if err := tx.Create(v).Error; err != nil {
		return err
	}
	return updateOne(tx.Model(&Skill{}).Omit("updated_at").
		Where("id=? AND user_id=? AND status=? AND review_status=? AND COALESCE(published_version_id,0)=0 AND COALESCE(review_revision,0)=?",
			s.Id, s.UserId, SkillStatusOn, SkillReviewPublished, s.ReviewRevision),
		map[string]any{"published_version_id": v.Id, "review_revision": s.ReviewRevision + 1})
}

// 早期 show_process 默认为真。没有过程画布也没有获准的复刻来源时，历史播放页
// 实际只提供成片。不能为这些作品推测私人画布，也不重写作品原有的公开设置。
func legacyPublicationScope(w Work) Work {
	if w.ProcessCanvasId() == 0 {
		w.ShowProcess = false
	}
	return w
}

func migrateWorkPublication(tx *gorm.DB, w, next *Work, apply bool) error {
	if w.AssetId <= 0 || w.VideoUrl == "" {
		return ErrNotFound
	}
	var asset Asset
	if err := migrationRows(tx, apply).Select("id,url").Where("id=? AND user_id=?", w.AssetId, w.UserId).First(&asset).Error; err != nil {
		return err
	}
	if asset.Url != w.VideoUrl {
		return ErrPublicationChanged
	}
	if !apply {
		// 只读事务不执行 FOR UPDATE。写入时 FreezeWorkVersion 将重新锁定并校验原画布。
		return previewPublicationCanvases(tx, next)
	}
	v, _, err := FreezeWorkVersion(tx, w, next, true)
	if err != nil {
		return err
	}
	if err = tx.Create(v).Error; err != nil {
		return err
	}
	if err = updateOne(tx.Model(&Work{}).Omit("updated_at").
		Where("id=? AND user_id=? AND status=? AND COALESCE(snapshot_id,0)=0", w.Id, w.UserId, WorkStatusPublished),
		map[string]any{"snapshot_id": v.Id}); err != nil {
		return err
	}
	return pinLegacyWorkLinks(tx, w, v.Id)
}

func previewPublicationCanvases(tx *gorm.DB, w *Work) error {
	if !w.ShowProcess && !w.CanClone() {
		return nil
	}
	ids := []int{w.ProcessCanvasId()}
	if w.CanClone() && w.SourceCanvasId != ids[0] {
		ids = append(ids, w.SourceCanvasId)
	}
	var rows []Canvas
	if err := tx.Select("id, user_id, graph, name, updated_at").Where("user_id=? AND id IN ?", w.UserId, ids).Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) != len(ids) {
		return ErrNotFound
	}
	for i := range rows {
		cv := &rows[i]
		if cv.Id == w.ProcessCanvasId() {
			if _, err := BuildWorkProcess(tx, w, cv); err != nil {
				return err
			}
		}
		if w.CanClone() && cv.Id == w.SourceCanvasId {
			if _, err := freezeCloneHints(tx, cv); err != nil {
				return err
			}
		}
	}
	return nil
}

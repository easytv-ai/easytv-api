package model

import (
	"database/sql"
	"errors"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrProjectPurgeBlocked = errors.New("项目仍有关联内容、进行中的任务或无法确认的回收批次，请先恢复项目核对")

// PurgeDeletedProject 只接受当前空间中的单个回收站项目，不能靠传作者 ID
// 代替实际操作人。删除原始画布时不请求存储服务，不删除作品、素材或任务。
func PurgeDeletedProject(actor, teamID, projectID int) error {
	if actor <= 0 || projectID <= 0 || teamID < 0 {
		return ErrNotFound
	}
	if common.GetEnvOrDefaultBool("ASSET_PURGE_DISABLED", false) {
		return ErrPurgePaused
	}
	if !StorageTrackingEnabled(DB) || DB.Statement.SkipHooks || DB.SkipDefaultTransaction || DB.DryRun {
		return ErrAssetCheckIncomplete
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		return purgeDeletedProject(tx, actor, teamID, projectID)
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
}

func purgeDeletedProject(tx *gorm.DB, actor, teamID, projectID int) error {
	admin := false
	if teamID > 0 {
		m, err := LockTeamMembership(tx, teamID, actor)
		if errors.Is(err, ErrNotTeamMember) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if m.EffectivePermission() == TeamPermViewer {
			return ErrNotFound
		}
		admin = m.EffectivePermission() == TeamPermAdmin
	}
	lock := clause.Locking{Strength: "UPDATE"}
	var p Project
	if err := tx.Unscoped().Clauses(lock).Where("id=? AND team_id=? AND deleted_at IS NOT NULL", projectID, teamID).
		First(&p).Error; err != nil {
		return wrapNotFound(err)
	}
	if p.UserId <= 0 || (p.UserId != actor && !admin) {
		return ErrNotFound
	}
	// 不能按时间推测旧项目的画布归属，也不能牵连作者曾单独放入回收站的画布。
	if p.TrashBatch == "" {
		return ErrProjectPurgeBlocked
	}
	var rows []Canvas
	if err := tx.Unscoped().Clauses(lock).Select("id,user_id,deleted_at,trash_batch,share_enabled,share_token").
		Where("project_id=?", p.Id).Order("id").Find(&rows).Error; err != nil {
		return err
	}
	ids := make([]int, 0, len(rows))
	for _, cv := range rows {
		if !cv.DeletedAt.Valid || cv.UserId != p.UserId || cv.TrashBatch != p.TrashBatch || cv.ShareEnabled || cv.ShareToken != "" {
			return ErrProjectPurgeBlocked
		}
		ids = append(ids, cv.Id)
	}
	if err := checkProjectPurgeDependencies(tx, p.Id, ids); err != nil {
		return err
	}
	// 不改写异常跨空间记录或其他作者的素材。遇到混合归属时依赖复核失败，
	// 即使关联发生在项目进入回收站之前，也不能让删除留下悬空的项目编号。
	var assets []struct{ UserId, TeamId int }
	if err := tx.Unscoped().Model(&Asset{}).Clauses(lock).Select("user_id,team_id").Where("project_id=?", p.Id).Order("id").Find(&assets).Error; err != nil {
		return err
	}
	for _, a := range assets {
		if a.UserId != p.UserId || a.TeamId != p.TeamId {
			return ErrProjectPurgeBlocked
		}
	}
	if err := purgeProjectChildren(tx, &p, ids); err != nil {
		return err
	}
	// 素材包含个人、团队、副本、回收站记录，仅移除已不存在的项目归属。
	r := tx.Unscoped().Model(&Asset{}).Where("project_id=? AND user_id=? AND team_id=?", p.Id, p.UserId, p.TeamId).Update("project_id", 0)
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != int64(len(assets)) {
		return ErrProjectPurgeBlocked
	}
	r = tx.Unscoped().Where("id=? AND team_id=? AND user_id=? AND deleted_at IS NOT NULL AND trash_batch=?", p.Id, p.TeamId, p.UserId, p.TrashBatch).Delete(&Project{})
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return ErrProjectPurgeBlocked
	}
	return nil
}

func checkProjectPurgeDependencies(tx *gorm.DB, id int, canvases []int) error {
	const linked = "(project_id=? OR canvas_id IN ?)"
	for _, dep := range []struct {
		row   any
		where string
		args  []any
	}{
		{&Work{}, "project_id=? OR canvas_id IN ? OR source_canvas_id IN ?", []any{id, canvases, canvases}},
		{&Screenplay{}, linked, []any{id, canvases}},
		{&StorageReservation{}, "project_id=? AND state=? AND expires_at>?", []any{id, ReservationHeld, common.GetTimestamp()}},
		{&GenerationTask{}, linked + " AND status IN ?", []any{id, canvases, []string{TaskStatusPending, TaskStatusRunning}}},
		{&GenerationBatch{}, linked + " AND status IN ?", []any{id, canvases, []string{BatchRunning, BatchPaused}}},
		{&MediaJob{}, linked + " AND status IN ?", []any{id, canvases, []int{MediaStatusQueued, MediaStatusRunning}}},
		{&ComposeJob{}, "canvas_id IN ? AND status IN ?", []any{canvases, []int{ComposeStatusQueued, ComposeStatusRunning}}},
		{&CanvasTimeline{}, "canvas_id IN ? AND locked=1", []any{canvases}},
	} {
		var hit []int
		if err := tx.Model(dep.row).Clauses(clause.Locking{Strength: "UPDATE"}).Select("1").
			Where(dep.where, dep.args...).Limit(1).Find(&hit).Error; err != nil {
			return err
		}
		if len(hit) > 0 {
			return ErrProjectPurgeBlocked
		}
	}
	return nil
}

func purgeProjectChildren(tx *gorm.DB, p *Project, canvases []int) error {
	// 依附于项目的元数据才可级联。协作产生的其他成员内容不由本操作清除。
	for _, child := range []struct {
		row any
		key string
		ids []int
	}{
		{&ProjectComment{}, "project_id", []int{p.Id}},
		{&SeriesBible{}, "project_id", []int{p.Id}},
		{&CanvasChat{}, "canvas_id", canvases},
		{&ShotReview{}, "canvas_id", canvases},
		{&CanvasVersion{}, "canvas_id", canvases},
		{&CanvasTimeline{}, "canvas_id", canvases},
		{&Canvas{}, "id", canvases},
	} {
		if len(child.ids) == 0 {
			continue
		}
		q := tx.Unscoped().Model(child.row).Where(child.key+" IN ?", child.ids)
		var owned []struct{ Id, UserId int }
		if err := q.Session(&gorm.Session{}).Clauses(clause.Locking{Strength: "UPDATE"}).Select("id,user_id").Order("id").Find(&owned).Error; err != nil {
			return err
		}
		if len(owned) == 0 {
			continue
		}
		ids := make([]int, 0, len(owned))
		for _, row := range owned {
			if row.UserId != p.UserId {
				return ErrProjectPurgeBlocked
			}
			ids = append(ids, row.Id)
		}
		// 使用标准删除回调停用存储引用，保留文件及变更记录。
		r := q.Where("user_id=? AND id IN ?", p.UserId, ids).Delete(child.row)
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != int64(len(ids)) {
			return ErrProjectPurgeBlocked
		}
		if tracked, ok := child.row.(interface{ TableName() string }); ok && len(coverageFields(tracked.TableName())) > 0 {
			if err := tx.Where("owner_type=? AND owner_id IN ?", tracked.TableName(), ids).Delete(&StorageCoverage{}).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

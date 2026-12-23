package model

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

var ErrProjectPurgeBlocked = errors.New("项目仍有受保护的依赖或无法核实回收批次")
var ErrProjectPurgeChanged = errors.New("项目、素材引用或保留规则已变化，请重新预览")

const projectTrashPolicy = 1

// 自动清理必须验证到期时间。手动操作必须先预览，再带回同一份确认凭据。
type projectPurgeRequest struct {
	batch   string
	cutoff  int64
	policy  int
	expires int64
	manual  *manualProjectPurge
}

func (request *projectPurgeRequest) run(ctx context.Context, actor, teamID, projectID int) error {
	if actor <= 0 || projectID <= 0 || teamID < 0 {
		return ErrNotFound
	}
	if request.paused() {
		return ErrPurgePaused
	}
	if !StorageTrackingEnabled(DB) || DB.Statement.SkipHooks || DB.SkipDefaultTransaction || DB.DryRun {
		return ErrAssetCheckIncomplete
	}
	preview := request.manual != nil && request.manual.preview
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		q := tx
		if !preview {
			q = tx.Clauses(clause.Locking{Strength: "SHARE"})
		}
		policy, err := readPolicy(q)
		if err != nil {
			return err
		}
		if request.manual != nil {
			request.manual.policy = policy
		} else if !policy.AutomaticDue(common.GetTimestamp()) || request.paused() {
			return ErrPurgePaused
		}
		request.cutoff = min(request.cutoff, common.GetTimestamp()-int64(policy.ProjectDays)*daySeconds)
		if err := request.execute(tx, actor, teamID, projectID); err != nil || preview || !policy.Enabled {
			return err
		}
		// 项目与画布解绑后才能准确复核旧引用。只登记本项目仍然保留的普通来源。
		for after := 0; ; {
			scope := retiredSourceRows(tx).Where("origin_project_id=? AND team_id=?", projectID, teamID)
			if teamID == 0 {
				scope = scope.Where("user_id=?", actor)
			}
			page, err := retiredSourcePage(tx, scope, policy, after, true)
			if err != nil || page.Next == 0 {
				return err
			}
			after = page.Next
		}
	}, &sql.TxOptions{ReadOnly: preview, Isolation: sql.LevelRepeatableRead})
}

func projectRows(tx *gorm.DB, lock bool) *gorm.DB {
	if lock {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

func (request *projectPurgeRequest) execute(tx *gorm.DB, actor, teamID, projectID int) error {
	lock := request.manual == nil || !request.manual.preview
	admin := false
	if teamID > 0 {
		var m TeamMember
		err := projectRows(tx, lock).Where("team_id = ? AND user_id = ?", teamID, actor).Take(&m).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if m.EffectivePermission() == TeamPermViewer {
			return ErrNotFound
		}
		admin = request.manual != nil && m.EffectivePermission() == TeamPermAdmin
	}
	var p Project
	if err := projectRows(tx.Unscoped(), lock).Where("id=? AND team_id=? AND deleted_at IS NOT NULL", projectID, teamID).
		First(&p).Error; err != nil {
		return wrapNotFound(err)
	}
	if p.UserId <= 0 || (p.UserId != actor && !admin) {
		return ErrNotFound
	}
	if request.manual == nil {
		if !request.due(p) {
			return ErrProjectPurgeChanged
		}
	} else if !validRecoveryGroup(p) {
		return projectBlock("recovery_conflict")
	}
	var rows []Canvas
	if err := projectRows(tx.Unscoped(), lock).Select("id,user_id,project_id,deleted_at,trash_batch,share_enabled,share_token").
		Where("project_id=?", p.Id).Order("id").Find(&rows).Error; err != nil {
		return err
	}
	ids := make([]int, 0, len(rows))
	for _, cv := range rows {
		if cv.UserId != p.UserId {
			return projectBlock("ownership")
		}
		if !projectCanvasMatches(p, cv) || cv.ShareEnabled || cv.ShareToken != "" {
			return projectBlock("recovery_conflict")
		}
		ids = append(ids, cv.Id)
	}
	links, err := inspectProjectLinks(tx, []Project{p}, map[int][]int{p.Id: ids}, lock)
	if err != nil {
		return err
	}
	if links.blocked[p.Id] {
		if links.generating[p.Id] {
			return projectBlock("active_task")
		}
		return projectBlock("linked_content")
	}
	if err := checkProjectPurgeDependencies(tx, p.Id, ids, lock); err != nil {
		return err
	}
	// 团队成员可在同一项目里生成和上传。保留其文件和历史，仅解除已经消失的项目归属。
	var assets []Asset
	// 旧记录可能只靠任务画布定位项目。画布消失前先锁定这些记录，只为其保留来源快照和宽限期。
	// 清理候选仍须满足 removableProjectSource 中的直接归属校验。
	const projectAssets = `(project_id=? OR (COALESCE(project_id,0)=0 AND (user_id=? OR team_id>0) AND team_id=?
 AND deleted_at IS NULL AND (source_removed_at IS NULL OR source_remove_reason='expired') AND COALESCE(purpose,'')=''
 AND ` + assetOriginID + `=?))`
	if err := projectRows(tx.Unscoped().Model(&Asset{}), lock).Where(projectAssets, p.Id, p.UserId, p.TeamId, p.Id).Order("id").Find(&assets).Error; err != nil {
		return err
	}
	byAuthor := map[int][]Asset{p.UserId: nil}
	for _, a := range assets {
		if !projectSourceInSpace(p, a.UserId, a.TeamId) {
			return projectBlock("ownership")
		}
		byAuthor[a.UserId] = append(byAuthor[a.UserId], a)
	}
	if m := request.manual; m != nil {
		err := m.prepare(tx, actor, p, ids, assets, links)
		if err != nil || m.preview {
			return err
		}
	}
	if err := links.release(tx, p); err != nil {
		return err
	}
	if err := purgeProjectChildren(tx, &p, ids); err != nil {
		return err
	}
	for _, author := range moveIDs(byAuthor) {
		if err := archiveProjectSources(tx, p, author, byAuthor[author]); err != nil {
			return err
		}
	}
	q := tx.Unscoped().Where("id=? AND team_id=? AND user_id=? AND deleted_at IS NOT NULL", p.Id, p.TeamId, p.UserId)
	if p.TrashBatch == "" {
		q = q.Where("COALESCE(trash_batch,'')='' AND trash_policy=?", p.TrashPolicy)
	} else {
		q = q.Where("trash_batch=?", p.TrashBatch)
	}
	r := q.Delete(&Project{})
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return ErrProjectPurgeBlocked
	}
	if request.manual != nil {
		return request.manual.queueFiles(tx, p)
	}
	return nil
}

func projectSourceInSpace(p Project, author, team int) bool {
	return author > 0 && p.TeamId == team && (p.TeamId > 0 || p.UserId == author)
}

// 调用方已锁定项目与该作者的全部来源。解除归属不等同于移除来源或取消收录。
func archiveProjectSources(tx *gorm.DB, p Project, author int, assets []Asset) error {
	var media, inferred []int
	for _, a := range assets {
		if a.UserId != author || !projectSourceInSpace(p, a.UserId, a.TeamId) || a.ProjectId != 0 && a.ProjectId != p.Id {
			return projectBlock("ownership")
		}
		if a.ProjectId == 0 {
			inferred = append(inferred, a.Id)
		}
		if a.MediaPurgeProof != "" && a.DeletedAt.Valid {
			media = append(media, a.Id)
		}
	}
	verified, err := lockProjectMediaProofs(tx, media)
	if err != nil {
		return err
	}
	// 彻删后保留的普通来源从解除项目保护起算宽限期，避免旧项目一删就过期。
	// 用户已明确移除的记录不延长。未登记的旧素材在项目行删除后单独复核。
	origins := tx.Unscoped().Model(&Asset{}).Where("user_id=? AND team_id=?", author, p.TeamId)
	if len(inferred) > 0 {
		origins = origins.Where("(project_id=? OR (COALESCE(project_id,0)=0 AND id IN ?))", p.Id, inferred)
	} else {
		origins = origins.Where("project_id=?", p.Id)
	}
	r := origins.Updates(map[string]any{
		"last_unreferenced_at": gorm.Expr(`CASE WHEN deleted_at IS NULL
 AND (source_removed_at IS NULL OR source_remove_reason='expired') AND COALESCE(purpose,'')='' THEN GREATEST(COALESCE(last_unreferenced_at,0),?)
 ELSE last_unreferenced_at END`, common.GetTimestamp()),
		"project_id":          0,
		"origin_project_id":   gorm.Expr("CASE WHEN COALESCE(origin_project_id,0)=0 THEN ? ELSE origin_project_id END", p.Id),
		"origin_project_name": gorm.Expr("CASE WHEN COALESCE(origin_project_id,0) IN (0,?) THEN ? ELSE origin_project_name END", p.Id, p.Name),
	})
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != int64(len(assets)) {
		return ErrProjectPurgeBlocked
	}
	return refreshProjectMediaProofs(tx, verified, author, p.TeamId)
}

// 加工文件的核验凭证包含项目/团队归属。只允许本次事务锁定且原有签名
// 完全一致的记录更新归属，旧凭证失效或缺失的记录仍须人工核验。
func lockProjectMediaProofs(tx *gorm.DB, ids []int) ([]int, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var valid []int
	err := tx.Unscoped().Model(&Asset{}).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id IN ? AND deleted_at IS NOT NULL AND "+mediaCandidate+" AND media_purge_proof="+mediaFingerprint, ids).
		Order("id").Pluck("id", &valid).Error
	return valid, err
}

func refreshProjectMediaProofs(tx *gorm.DB, ids []int, owner, team int) error {
	if len(ids) == 0 {
		return nil
	}
	res := tx.Unscoped().Model(&Asset{}).Where("id IN ? AND user_id=? AND team_id=? AND deleted_at IS NOT NULL AND "+mediaCandidate, ids, owner, team).
		Update("media_purge_proof", gorm.Expr(mediaFingerprint))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != int64(len(ids)) {
		return ErrAssetCheckIncomplete
	}
	return nil
}

func (r *projectPurgeRequest) due(p Project) bool {
	if r.cutoff <= 0 || !p.DeletedAt.Valid || p.DeletedAt.Time.Unix() <= 0 || p.DeletedAt.Time.After(time.Unix(r.cutoff, 0)) ||
		p.TrashExpiresAt <= 0 || p.TrashExpiresAt > common.GetTimestamp() || r.expires != p.TrashExpiresAt ||
		p.TrashPolicy != r.policy || p.TrashBatch != r.batch {
		return false
	}
	return (p.TrashPolicy == projectTrashPolicy && legacyTrashBatch.MatchString(p.TrashBatch)) ||
		(p.TrashPolicy == unbatchedTrashPolicy && p.TrashBatch == "")
}

func projectCleanupPaused() bool {
	return common.IsDevInstance() || common.GetEnvOrDefaultBool("ASSET_AUTO_PURGE_DISABLED", false) || common.GetEnvOrDefaultBool("ASSET_PURGE_DISABLED", false)
}

// 仅处理已登记且到期的项目。每个项目单独提交，生成、上传等来源仍按各自期限保留。
func SweepExpiredProjects(ctx context.Context, cutoff int64) error {
	if cutoff <= 0 || cutoff >= common.GetTimestamp() || projectCleanupPaused() {
		return ErrPurgePaused
	}
	var batch []Project
	var firstErr error
	err := DB.WithContext(ctx).Unscoped().Select("id,user_id,team_id,trash_batch,trash_policy,trash_expires_at").
		Where("trash_policy IN ? AND deleted_at IS NOT NULL AND deleted_at<=? AND trash_expires_at>0 AND trash_expires_at<=?", []int{projectTrashPolicy, unbatchedTrashPolicy}, time.Unix(cutoff, 0), common.GetTimestamp()).
		FindInBatches(&batch, 32, func(_ *gorm.DB, _ int) error {
			for _, p := range batch {
				if err := ctx.Err(); err != nil {
					return err
				}
				r := projectPurgeRequest{batch: p.TrashBatch, cutoff: cutoff, policy: p.TrashPolicy, expires: p.TrashExpiresAt}
				err := r.run(ctx, p.UserId, p.TeamId, p.Id)
				if errors.Is(err, ErrPurgePaused) {
					return err
				}
				if errors.Is(err, ErrProjectPurgeBlocked) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrProjectPurgeChanged) {
					continue
				}
				if err != nil && firstErr == nil {
					firstErr = err
				}
			}
			return nil
		}).Error
	if err != nil {
		return err
	}
	return firstErr
}

type projectDependency struct {
	row            any
	columns, where string
	args           []any
}

// 迁移试算与实际彻删使用同一组查询条件。批量核验需要知道每条依赖涉及哪些项目。
func projectDependencies(projects, canvases []int) []projectDependency {
	key, target := "project_id IN ?", any(projects)
	if len(projects) == 1 {
		key, target = "project_id=?", projects[0]
	}
	linked := "(" + key + " OR canvas_id IN ?)"
	return []projectDependency{
		{&StorageReservation{}, "project_id", key + " AND state=? AND expires_at>?", []any{target, ReservationHeld, common.GetTimestamp()}},
		{&GenerationTask{}, "project_id,canvas_id", linked + " AND status IN ?", []any{target, canvases, []string{TaskStatusPending, TaskStatusRunning}}},
		{&GenerationBatch{}, "project_id,canvas_id", linked + " AND status IN ?", []any{target, canvases, []string{BatchRunning, BatchPaused}}},
		{&MediaJob{}, "project_id,canvas_id", linked + " AND status IN ?", []any{target, canvases, []int{MediaStatusQueued, MediaStatusRunning}}},
		{&ComposeJob{}, "canvas_id", "canvas_id IN ? AND status IN ?", []any{canvases, []int{ComposeStatusQueued, ComposeStatusRunning}}},
		{&CanvasTimeline{}, "canvas_id", "canvas_id IN ? AND locked=1", []any{canvases}},
	}
}

func checkProjectPurgeDependencies(tx *gorm.DB, id int, canvases []int, lock bool) error {
	for _, dep := range projectDependencies([]int{id}, canvases) {
		var hit []int
		if err := projectRows(tx.Model(dep.row), lock).Select("1").
			Where(dep.where, dep.args...).Limit(1).Find(&hit).Error; err != nil {
			return err
		}
		if len(hit) > 0 {
			if _, timeline := dep.row.(*CanvasTimeline); timeline {
				return projectBlock("locked_timeline")
			}
			return projectBlock("active_task")
		}
	}
	return nil
}

func purgeProjectChildren(tx *gorm.DB, p *Project, canvases []int) error {
	err := visitProjectChildren(tx, p, canvases, true, func(q *gorm.DB, row schema.Tabler, ids []int) error {
		// 使用标准删除回调停用存储引用，保留文件及变更记录。
		owner := "user_id=?"
		if _, ok := row.(*ProjectComment); ok {
			owner = "(user_id=? OR deleted_at IS NOT NULL)"
		}
		r := q.Where(owner+" AND id IN ?", p.UserId, ids).Delete(row)
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != int64(len(ids)) {
			return ErrProjectPurgeBlocked
		}
		if len(coverageFields(row.TableName())) > 0 {
			return tx.Where("owner_type=? AND owner_id IN ?", row.TableName(), ids).Delete(&StorageCoverage{}).Error
		}
		return nil
	})
	if err != nil || len(canvases) == 0 || !StorageTrackingEnabled(tx) {
		return err
	}
	// 仅解除本次彻删画布的临时引用。已保存的引用由各自的回调处理。
	return tx.Where("owner_type='canvas_draft' AND owner_id IN ? AND active=0", canvases).Delete(&StorageFileRef{}).Error
}

type projectChild struct {
	row schema.Tabler
	key string
	ids []int
}

func projectChildren(projects, canvases []int) []projectChild {
	return []projectChild{
		{&ProjectComment{}, "project_id", projects},
		{&SeriesBible{}, "project_id", projects},
		{&CanvasChat{}, "canvas_id", canvases},
		{&ShotReview{}, "canvas_id", canvases},
		{&CanvasVersion{}, "canvas_id", canvases},
		{&CanvasTimeline{}, "canvas_id", canvases},
		{&Canvas{}, "id", canvases},
	}
}

func visitProjectChildren(tx *gorm.DB, p *Project, canvases []int, lock bool, visit func(*gorm.DB, schema.Tabler, []int) error) error {
	// 依附于项目的元数据才可级联。协作产生的其他成员内容不由本操作清除。
	for _, child := range projectChildren([]int{p.Id}, canvases) {
		if len(child.ids) == 0 {
			continue
		}
		q := tx.Unscoped().Model(child.row).Where(child.key+" IN ?", child.ids)
		var owned []struct {
			Id, UserId int
			Retired    bool
		}
		if err := projectRows(q.Session(&gorm.Session{}), lock).Select("id,user_id" + child.retiredCommentColumn()).Order("id").Find(&owned).Error; err != nil {
			return err
		}
		if len(owned) == 0 {
			continue
		}
		ids := make([]int, 0, len(owned))
		for _, row := range owned {
			if row.UserId != p.UserId && !row.Retired {
				return projectBlock("ownership")
			}
			ids = append(ids, row.Id)
		}
		if err := visit(q, child.row, ids); err != nil {
			return err
		}
	}
	return nil
}

// 已被作者或项目所有者移除的批注没有恢复入口，不能永久阻塞团队项目。
// 不使用通用 deleted_at 条件，以免误删其他成员仍可恢复的版本、画布等内容。
func (child projectChild) retiredCommentColumn() string {
	if _, ok := child.row.(*ProjectComment); ok {
		return ", (deleted_at IS NOT NULL) AS retired"
	}
	return ""
}

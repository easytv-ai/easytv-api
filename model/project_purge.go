package model

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

var ErrProjectPurgeBlocked = errors.New("项目仍有关联内容、进行中的任务或无法确认的回收批次，请先恢复项目核对")
var ErrProjectPurgeChanged = errors.New("项目、素材引用或权限已变化，请重新预览后确认")

const projectTrashPolicy = 1

type ProjectPurgePlan struct {
	Total    int    `json:"total"`
	Library  int    `json:"library"`
	InUse    int    `json:"in_use"`
	Unused   int    `json:"unused"`
	Canvases int    `json:"canvases"`
	Revision string `json:"revision"`
	Blocked  bool   `json:"blocked"`
	Reason   string `json:"reason,omitempty"`
}

type projectPurgeRequest struct {
	preview      bool
	revision     string
	removeUnused bool
	graceDays    int
	batch        string
	cutoff       int64
	plan         ProjectPurgePlan
}

func PreviewProjectPurge(ctx context.Context, actor, teamID, projectID int) (ProjectPurgePlan, error) {
	request := projectPurgeRequest{preview: true}
	err := request.run(ctx, actor, teamID, projectID)
	if errors.Is(err, ErrProjectPurgeBlocked) || errors.Is(err, ErrPurgePaused) {
		return ProjectPurgePlan{Blocked: true, Reason: err.Error()}, nil
	}
	return request.plan, err
}

func ConfirmProjectPurge(ctx context.Context, actor, teamID, projectID int, revision string, removeUnused bool) error {
	if len(revision) != 64 {
		return ErrProjectPurgeChanged
	}
	request := projectPurgeRequest{revision: revision, removeUnused: removeUnused}
	if removeUnused {
		policy, err := ReadRetentionPolicy()
		if err != nil {
			return err
		}
		request.graceDays = policy.GraceDays
	}
	return request.run(ctx, actor, teamID, projectID)
}

// PurgeDeletedProject 只接受当前空间中的单个回收站项目，不能靠传作者 ID
// 代替实际操作人。删除原始画布时不请求存储服务，不删除作品、素材或任务。
func PurgeDeletedProject(actor, teamID, projectID int) error {
	return (&projectPurgeRequest{}).run(context.Background(), actor, teamID, projectID)
}

func (request *projectPurgeRequest) run(ctx context.Context, actor, teamID, projectID int) error {
	if actor <= 0 || projectID <= 0 || teamID < 0 {
		return ErrNotFound
	}
	if common.GetEnvOrDefaultBool("ASSET_PURGE_DISABLED", false) {
		return ErrPurgePaused
	}
	if !StorageTrackingEnabled(DB) || DB.Statement.SkipHooks || DB.SkipDefaultTransaction || DB.DryRun {
		return ErrAssetCheckIncomplete
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return request.execute(tx, actor, teamID, projectID)
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
}

func purgeDeletedProject(tx *gorm.DB, actor, teamID, projectID int) error {
	return (&projectPurgeRequest{}).execute(tx, actor, teamID, projectID)
}

func (request *projectPurgeRequest) execute(tx *gorm.DB, actor, teamID, projectID int) error {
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
	if request.cutoff != 0 && !request.due(p) {
		return ErrProjectPurgeChanged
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
	var assets []Asset
	if err := tx.Unscoped().Model(&Asset{}).Clauses(lock).Where("project_id=?", p.Id).Order("id").Find(&assets).Error; err != nil {
		return err
	}
	for _, a := range assets {
		if a.UserId != p.UserId || a.TeamId != p.TeamId {
			return ErrProjectPurgeBlocked
		}
	}
	if request.preview || request.revision != "" {
		owners := projectOwners{"project": {p.Id: true}}
		children := map[string][]int{}
		if err := visitProjectChildren(tx, &p, ids, func(_ *gorm.DB, row schema.Tabler, ownerIDs []int) error {
			table := row.TableName()
			children[table] = ownerIDs
			owners.add(table, ownerIDs...)
			return nil
		}); err != nil {
			return err
		}
		unused, err := request.classify(tx, actor, p, assets, owners, children)
		if err != nil || request.preview {
			return err
		}
		if request.revision != request.plan.Revision {
			return ErrProjectPurgeChanged
		}
		if request.removeUnused && len(unused) > 0 {
			if err := request.removeSources(tx, actor, p, unused); err != nil {
				return err
			}
		}
	}
	if err := purgeProjectChildren(tx, &p, ids); err != nil {
		return err
	}
	var media []int
	for _, a := range assets {
		if a.MediaPurgeProof != "" && a.DeletedAt.Valid {
			media = append(media, a.Id)
		}
	}
	verified, err := lockProjectMediaProofs(tx, media)
	if err != nil {
		return err
	}
	// 素材包含个人、团队、副本、回收站记录，仅移除已不存在的项目归属。
	r := tx.Unscoped().Model(&Asset{}).Where("project_id=? AND user_id=? AND team_id=?", p.Id, p.UserId, p.TeamId).
		Updates(map[string]any{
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
	if err := refreshProjectMediaProofs(tx, verified, p.UserId, p.TeamId); err != nil {
		return err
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

// 引用以表和行标识。同一个数字在三个业务表中可能指向不同对象。
type projectOwners map[string]map[int]bool

func (o projectOwners) add(table string, ids ...int) {
	if o[table] == nil {
		o[table] = make(map[int]bool)
	}
	for _, id := range ids {
		o[table][id] = true
	}
}

func (o projectOwners) contains(r StorageFileRef) bool {
	return o[r.OwnerType][r.OwnerId]
}

// 只允许作者移除自己明确来自本项目、已登记的普通来源。旧归属、未确认
// 的文件和团队管理员代删他人项目均只能解除项目关系。
func removableProjectSource(a Asset, actor int, p Project) bool {
	if actor != p.UserId || a.UserId != actor || a.TeamId != p.TeamId || a.ProjectId != p.Id ||
		a.OriginProjectId != p.Id || a.RetentionPolicy <= 0 || a.Id <= 0 || a.FileId <= 0 ||
		a.DeletedAt.Valid || a.LibraryCategory != "" || a.Purpose != "" || a.SourceRemovedAt != 0 {
		return false
	}
	switch a.Source {
	case AssetSourceUpload, AssetSourceGenerated, AssetSourceCompose, AssetSourceImport:
		return true
	default:
		return false
	}
}

func (request *projectPurgeRequest) classify(tx *gorm.DB, actor int, p Project, assets []Asset, owners projectOwners, children map[string][]int) ([]int, error) {
	plan := ProjectPurgePlan{Canvases: len(children["canvas"])}
	var candidates []Asset
	for _, a := range assets {
		if a.DeletedAt.Valid || a.IsAuxiliary() {
			continue
		}
		plan.Total++
		if a.LibraryCategory != "" {
			plan.Library++
		} else if removableProjectSource(a, actor, p) {
			candidates = append(candidates, a)
		}
	}
	var unused []int
	for len(candidates) > 0 {
		group := candidates[:min(len(candidates), AssetRemovalLimit)]
		candidates = candidates[len(group):]
		protected, err := RetentionProtectedBatch(tx, group, owners.contains)
		if err != nil {
			return nil, err
		}
		for _, a := range group {
			if !protected[a.Id] {
				unused = append(unused, a.Id)
			}
		}
	}
	plan.Unused = len(unused)
	plan.InUse = plan.Total - plan.Library - plan.Unused
	// 摘要涵盖同批子记录、归属、分类与具体候选 ID，不能只比较数量。
	raw, err := json.Marshal([]any{actor, p.Id, p.UserId, p.TeamId, p.TrashBatch, p.DeletedAt, children, assets, unused})
	if err != nil {
		return nil, err
	}
	plan.Revision = digest(string(raw))
	request.plan = plan
	return unused, nil
}

func (request *projectPurgeRequest) removeSources(tx *gorm.DB, actor int, p Project, ids []int) error {
	if request.graceDays <= 0 || actor != p.UserId {
		return ErrProjectPurgeBlocked
	}
	now := common.GetTimestamp()
	q := tx.Model(&Asset{}).Where("id IN ? AND user_id=? AND team_id=? AND project_id=? AND origin_project_id=?", ids, actor, p.TeamId, p.Id, p.Id).
		Where("source_removed_at IS NULL AND COALESCE(library_category,'')='' AND COALESCE(purpose,'')='' AND retention_policy>0")
	r := q.Updates(map[string]any{
		"source_removed_at": now, "source_remove_reason": "project",
		"recycle_after": gorm.Expr("GREATEST(COALESCE(recycle_after,0), ?)", now+int64(request.graceDays)*86400),
	})
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != int64(len(ids)) {
		return ErrProjectPurgeChanged
	}
	return nil
}

func (r *projectPurgeRequest) due(p Project) bool {
	return r.cutoff > 0 && p.TrashExpiresAt > 0 && p.TrashExpiresAt <= common.GetTimestamp() && p.DeletedAt.Valid && p.TrashPolicy == projectTrashPolicy && p.TrashBatch != "" &&
		p.TrashBatch == r.batch && !p.DeletedAt.Time.After(time.Unix(r.cutoff, 0))
}

// 自动回收只处理新策略下明确成批移入的项目，始终保留独立的来源记录。
// 每个项目独立提交，无法核验或仍有依赖的项目下次重查。
func SweepExpiredProjects(ctx context.Context, cutoff int64) error {
	if cutoff <= 0 || cutoff >= common.GetTimestamp() || common.IsDevInstance() || common.GetEnvOrDefaultBool("ASSET_AUTO_PURGE_DISABLED", false) || common.GetEnvOrDefaultBool("ASSET_PURGE_DISABLED", false) {
		return ErrPurgePaused
	}
	var batch []Project
	var firstErr error
	err := DB.WithContext(ctx).Unscoped().Select("id,user_id,team_id,trash_batch").
		Where("trash_policy=? AND trash_batch<>'' AND deleted_at IS NOT NULL AND deleted_at<=? AND trash_expires_at>0 AND trash_expires_at<=?", projectTrashPolicy, time.Unix(cutoff, 0), common.GetTimestamp()).
		FindInBatches(&batch, 32, func(_ *gorm.DB, _ int) error {
			policy, err := ReadRetentionPolicy()
			if err != nil {
				return err
			}
			if !policy.AutomaticDue(common.GetTimestamp()) {
				return ErrPurgePaused
			}
			batchCutoff := min(cutoff, common.GetTimestamp()-int64(policy.ProjectDays)*daySeconds)
			for _, p := range batch {
				if err := ctx.Err(); err != nil {
					return err
				}
				r := projectPurgeRequest{batch: p.TrashBatch, cutoff: batchCutoff}
				err := r.run(ctx, p.UserId, p.TeamId, p.Id)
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
		{&Work{}, "project_id,canvas_id,source_canvas_id", key + " OR canvas_id IN ? OR source_canvas_id IN ?", []any{target, canvases, canvases}},
		{&Screenplay{}, "project_id,canvas_id", linked, []any{target, canvases}},
		{&StorageReservation{}, "project_id", key + " AND state=? AND expires_at>?", []any{target, ReservationHeld, common.GetTimestamp()}},
		{&GenerationTask{}, "project_id,canvas_id", linked + " AND status IN ?", []any{target, canvases, []string{TaskStatusPending, TaskStatusRunning}}},
		{&GenerationBatch{}, "project_id,canvas_id", linked + " AND status IN ?", []any{target, canvases, []string{BatchRunning, BatchPaused}}},
		{&MediaJob{}, "project_id,canvas_id", linked + " AND status IN ?", []any{target, canvases, []int{MediaStatusQueued, MediaStatusRunning}}},
		{&ComposeJob{}, "canvas_id", "canvas_id IN ? AND status IN ?", []any{canvases, []int{ComposeStatusQueued, ComposeStatusRunning}}},
		{&CanvasTimeline{}, "canvas_id", "canvas_id IN ? AND locked=1", []any{canvases}},
	}
}

func checkProjectPurgeDependencies(tx *gorm.DB, id int, canvases []int) error {
	for _, dep := range projectDependencies([]int{id}, canvases) {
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
	return visitProjectChildren(tx, p, canvases, func(q *gorm.DB, row schema.Tabler, ids []int) error {
		// 使用标准删除回调停用存储引用，保留文件及变更记录。
		r := q.Where("user_id=? AND id IN ?", p.UserId, ids).Delete(row)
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

func visitProjectChildren(tx *gorm.DB, p *Project, canvases []int, visit func(*gorm.DB, schema.Tabler, []int) error) error {
	// 依附于项目的元数据才可级联。协作产生的其他成员内容不由本操作清除。
	for _, child := range projectChildren([]int{p.Id}, canvases) {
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
		if err := visit(q, child.row, ids); err != nil {
			return err
		}
	}
	return nil
}

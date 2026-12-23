package model

import (
	"regexp"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 等待状态没有到期时间，不能参与到期巡检。
// 按项目恢复时，已有恢复流程会一起清除批次、策略和期限。
const legacyProjectWaiting = 2

// 没有原始批次的早期项目使用独立标识，不伪造批次。
const unbatchedTrashPolicy = 3

// 历史单删画布可以早于项目进入回收站。不同批次只接纳同一项目、同一作者、
// 不晚于项目删除的历史记录。晚于本批或批次损坏的画布仍阻止彻删。
func projectCanvasMatches(p Project, c Canvas) bool {
	if p.Id <= 0 || c.ProjectId != p.Id || p.UserId <= 0 || c.UserId != p.UserId ||
		!p.DeletedAt.Valid || !c.DeletedAt.Valid || c.DeletedAt.Time.Unix() <= 0 {
		return false
	}
	if p.TrashBatch == "" {
		return c.TrashBatch == "" && (p.TrashPolicy == 0 || p.TrashPolicy == legacyProjectWaiting || p.TrashPolicy == unbatchedTrashPolicy)
	}
	if c.TrashBatch == p.TrashBatch {
		return true
	}
	return !c.DeletedAt.Time.After(p.DeletedAt.Time) && (c.TrashBatch == "" || legacyTrashBatch.MatchString(c.TrashBatch))
}

var legacyTrashBatch = regexp.MustCompile("^[a-zA-Z0-9]{32}$")

func legacyProjectRows(tx *gorm.DB) *gorm.DB {
	return tx.Unscoped().Model(&Project{}).Where("deleted_at IS NOT NULL AND trash_policy=0")
}

// 调用者在正式纳入时已锁定该页项目。试算只用一致性读，不获取排他锁。
// 只读归属及依赖字段，不加载画布内容，不修改旧素材或引用。
func classifyLegacyProjects(tx *gorm.DB, rows []Project, lock bool) (eligible []int, protected int, unresolved int, err error) {
	projects := make(map[int]Project)
	var ids, users, teams []int
	var valid []Project
	for _, p := range rows {
		if p.Id <= 0 || p.UserId <= 0 || p.TeamId < 0 || p.TrashPolicy != 0 || p.TrashExpiresAt != 0 ||
			!p.DeletedAt.Valid || p.DeletedAt.Time.Unix() <= 0 || (p.TrashBatch != "" && !legacyTrashBatch.MatchString(p.TrashBatch)) {
			unresolved++
			continue
		}
		projects[p.Id] = p
		valid = append(valid, p)
		ids = append(ids, p.Id)
		users = append(users, p.UserId)
		if p.TeamId > 0 {
			teams = append(teams, p.TeamId)
		}
	}
	if len(ids) == 0 {
		return
	}
	query := func(model any) *gorm.DB {
		q := tx.Model(model)
		if lock {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		return q
	}
	invalid, blocked := map[int]bool{}, map[int]bool{}
	var owners []int
	if err = query(&User{}).Where("id IN ?", users).Pluck("id", &owners).Error; err != nil {
		return
	}
	known := map[int]bool{}
	for _, id := range owners {
		known[id] = true
	}
	members := map[[2]int]bool{}
	if len(teams) > 0 {
		var list []TeamMember
		if err = query(&TeamMember{}).Select("team_id,user_id,role,permission").
			Where("team_id IN ? AND user_id IN ?", teams, users).Find(&list).Error; err != nil {
			return
		}
		for _, m := range list {
			members[[2]int{m.TeamId, m.UserId}] = m.EffectivePermission() != TeamPermViewer
		}
	}
	var canvases []Canvas
	if err = query(&Canvas{}).Unscoped().Select("id,user_id,project_id,deleted_at,trash_batch,share_enabled,share_token").
		Where("project_id IN ?", ids).Order("id").Find(&canvases).Error; err != nil {
		return
	}
	var canvasIDs []int
	canvasProjects := map[int]int{}
	byProject := map[int][]int{}
	for _, cv := range canvases {
		p := projects[cv.ProjectId]
		switch {
		case !projectCanvasMatches(p, cv):
			invalid[p.Id] = true
		case cv.ShareEnabled || cv.ShareToken != "":
			blocked[p.Id] = true
		}
		canvasProjects[cv.Id] = p.Id
		byProject[p.Id] = append(byProject[p.Id], cv.Id)
		canvasIDs = append(canvasIDs, cv.Id)
	}
	links, err := inspectProjectLinks(tx, valid, byProject, lock)
	if err != nil {
		return
	}
	for id := range links.blocked {
		blocked[id] = true
	}
	for _, dep := range projectDependencies(ids, canvasIDs) {
		var hits []struct{ ProjectId, CanvasId int }
		if err = query(dep.row).Select(dep.columns).Where(dep.where, dep.args...).Find(&hits).Error; err != nil {
			return
		}
		for _, r := range hits {
			blocked[r.ProjectId] = true
			blocked[canvasProjects[r.CanvasId]] = true
		}
	}
	var assets []struct{ ProjectId, UserId, TeamId int }
	if err = query(&Asset{}).Unscoped().Select("project_id,user_id,team_id").Where("project_id IN ?", ids).Find(&assets).Error; err != nil {
		return
	}
	for _, a := range assets {
		if !projectSourceInSpace(projects[a.ProjectId], a.UserId, a.TeamId) {
			invalid[a.ProjectId] = true
		}
	}
	for _, child := range projectChildren(ids, canvasIDs) {
		if len(child.ids) == 0 || child.key == "id" { // 画布归属已随批次检查。
			continue
		}
		var owned []struct {
			Target, UserId int
			Retired        bool
		}
		if err = query(child.row).Unscoped().Select(child.key+" AS target,user_id"+child.retiredCommentColumn()).Where(child.key+" IN ?", child.ids).Find(&owned).Error; err != nil {
			return
		}
		for _, row := range owned {
			id := row.Target
			if child.key == "canvas_id" {
				id = canvasProjects[id]
			}
			if row.UserId != projects[id].UserId && !row.Retired {
				invalid[id] = true
			}
		}
	}
	for _, id := range ids {
		p := projects[id]
		switch {
		case invalid[id] || !known[p.UserId] || p.TeamId > 0 && !members[[2]int{p.TeamId, p.UserId}]:
			unresolved++
		case blocked[id]:
			protected++
		default:
			eligible = append(eligible, id)
		}
	}
	return
}

// 只提交本事务中复核并锁定的项目。恢复或其他批次抢先纳入时整批回滚。
func stageLegacyProjects(tx *gorm.DB, ids []int) error {
	if len(ids) == 0 {
		return nil
	}
	r := legacyProjectRows(tx).Where("id IN ? AND COALESCE(CHAR_LENGTH(trash_batch),0) IN (0,32) AND COALESCE(trash_expires_at,0)=0", ids).
		UpdateColumn("trash_policy", legacyProjectWaiting)
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != int64(len(ids)) {
		return ErrRetentionConflict
	}
	return nil
}

func projectEnrollmentFields(p RetentionPolicy, now int64) map[string]any {
	return map[string]any{
		"trash_policy":     gorm.Expr("CASE WHEN COALESCE(trash_batch,'')='' THEN ? ELSE ? END", unbatchedTrashPolicy, projectTrashPolicy),
		"trash_expires_at": now + int64(p.ProjectDays)*daySeconds,
	}
}

// 首次开启时只给仍在等待的项目设置完整恢复期。实际彻删仍执行同批次、
// 所有者、项目依赖和子记录的锁内复核，重新开启不会改写既有期限。
func activateLegacyProjects(tx *gorm.DB, p RetentionPolicy) error {
	if !p.Enabled || p.CreatedAt <= 0 || !p.valid() {
		return ErrRetentionInvalid
	}
	return tx.Unscoped().Model(&Project{}).
		Where("trash_policy=? AND deleted_at IS NOT NULL AND COALESCE(CHAR_LENGTH(trash_batch),0) IN (0,32) AND COALESCE(trash_expires_at,0)=0", legacyProjectWaiting).
		UpdateColumns(projectEnrollmentFields(p, p.CreatedAt)).Error
}

package model

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"easytv-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Project 项目：用户创作的容器，一个项目下可有多个画布与资产。见 API.md 1.1。
type Project struct {
	Id          int    `json:"id" gorm:"comment:项目ID"`
	UserId      int    `json:"user_id" gorm:"index;comment:所有者用户ID"`
	TeamId      int    `json:"team_id" gorm:"index;default:0;comment:所属团队空间ID（0 个人空间，API.md 20）"`
	Name        string `json:"name" gorm:"type:varchar(100);comment:项目名"`
	Description string `json:"description" gorm:"type:varchar(500);default:'';comment:描述"`
	// SourceWorkId 做同款复制出来的项目记来源作品。0 表示不是从作品复制来的。不进项目接口。
	SourceWorkId   int            `json:"-" gorm:"index;default:0;comment:做同款来源作品 ID，0 表示不是从作品复制来的项目"`
	CoverUrl       string         `json:"cover_url" gorm:"type:varchar(500);default:'';comment:封面地址"`
	Status         int            `json:"status" gorm:"default:1;comment:状态：1=正常"`
	CreatedAt      int64          `json:"created_at" gorm:"bigint;comment:创建时间（Unix 秒）"`
	UpdatedAt      int64          `json:"updated_at" gorm:"bigint;comment:更新时间（Unix 秒）"`
	DeletedAt      gorm.DeletedAt `json:"deleted_at" gorm:"index;comment:回收站时间"`
	TrashBatch     string         `json:"-" gorm:"type:char(32);comment:项目级联移除批次"`
	TrashAssets    bool           `json:"trash_assets,omitempty" gorm:"default:false;comment:未收录的生成和上传记录随项目显示在回收站"`
	TrashPolicy    int            `json:"-" gorm:"default:0;index;comment:本次回收适用的自动清理版本，0 为不自动处理"`
	TrashExpiresAt int64          `json:"trash_expires_at,omitempty" gorm:"default:0;index;comment:入回收站时承诺的最早自动处理时间"`

	// CanvasId 列表附带：该项目最近更新的画布 id（非表字段）
	CanvasId int `json:"canvas_id" gorm:"-"`
	// OpenComments 未解决批注数（API.md 10.10；非表字段）
	OpenComments int `json:"open_comments" gorm:"-"`
	// OwnerNickname / TeamShared 团队视图用（非表字段）
	OwnerNickname string `json:"owner_nickname,omitempty" gorm:"-"`
	TeamShared    bool   `json:"team_shared,omitempty" gorm:"-"`
	// 团队空间列表 / 详情附带（API.md 20，非表字段）：作者 id 与当前用户对这个项目能做什么
	OwnerId    int    `json:"owner_id" gorm:"-"`
	Permission string `json:"permission,omitempty" gorm:"-"`
	CanEdit    bool   `json:"can_edit" gorm:"-"`
	CanDelete  bool   `json:"can_delete" gorm:"-"`
	CanMove    bool   `json:"can_move" gorm:"-"`
}

func (Project) TableName() string { return "project" }

// backfillProjectSourceWork 把旧的「做同款：来自作品 #id」说明写成可查询的来源作品号。
// 说明被改过的项目不动。已有来源号的不覆盖。
func backfillProjectSourceWork() error {
	prefix := "做同款：来自作品 #"
	return DB.Exec(
		"UPDATE project SET source_work_id = CAST(SUBSTRING(description, ?) AS UNSIGNED) WHERE source_work_id = 0 AND description REGEXP ?",
		utf8.RuneCountInString(prefix)+1,
		"^"+prefix+"[0-9]+$",
	).Error
}

const ProjectStatusNormal = 1

var ErrNotFound = errors.New("资源不存在")

// Insert 创建项目。
func (p *Project) Insert() error {
	now := common.GetTimestamp()
	p.CreatedAt = now
	p.UpdatedAt = now
	if p.Status == 0 {
		p.Status = ProjectStatusNormal
	}
	return DB.Create(p).Error
}

// GetUserProject 按用户 + ID 查询（不含回收站）。
func GetUserProject(userId, id int) (*Project, error) {
	p := &Project{}
	if err := DB.Where("id = ? AND user_id = ?", id, userId).First(p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return p, nil
}

// GetUserProjects 个人空间项目列表（不含回收站、不含已移入团队的），附带最近画布 id。
func GetUserProjects(userId int, keyword string, pageInfo *common.PageInfo) (list []*Project, total int64, err error) {
	query := DB.Model(&Project{}).Where("user_id = ? AND team_id = 0", userId)
	if keyword != "" {
		query = query.Where("name LIKE ?", "%"+keyword+"%")
	}
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = query.Order("updated_at desc, id desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	if err != nil {
		return nil, 0, err
	}
	attachLatestCanvas(list)
	attachProjectCovers(list)
	return list, total, nil
}

func GetTrashProjectsInSpace(userId, teamId int, pageInfo *common.PageInfo) ([]*Project, int64, error) {
	return ListTrashProjects(userId, teamId, false, pageInfo)
}

// 旧客户端及清空本人回收站始终只列自己的项目。管理员显式查看时也只返回本团队。
func ListTrashProjects(userId, teamId int, includeManaged bool, pageInfo *common.PageInfo) (list []*Project, total int64, err error) {
	if userId <= 0 || teamId < 0 {
		return nil, 0, ErrNotFound
	}
	query := DB.Unscoped().Model(&Project{}).Where("team_id = ? AND deleted_at IS NOT NULL", teamId)
	if includeManaged && teamId > 0 {
		query = query.Where(`(project.user_id=? OR EXISTS (SELECT 1 FROM team_member m WHERE m.team_id=project.team_id
 AND m.user_id=? AND (m.role='owner' OR m.permission='admin')))`, userId, userId)
	} else {
		query = query.Where("user_id = ?", userId)
	}
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = query.Order("deleted_at desc, id desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	if err != nil {
		return nil, 0, err
	}
	attachProjectCovers(list)
	if includeManaged && teamId > 0 {
		attachProjectOwners(list)
	}
	return list, total, nil
}

// attachLatestCanvas 为项目列表填充最近更新的画布 id。
func attachLatestCanvas(list []*Project) {
	if len(list) == 0 {
		return
	}
	ids := make([]int, 0, len(list))
	for _, p := range list {
		ids = append(ids, p.Id)
	}
	type row struct {
		ProjectId int
		Id        int
	}
	var rows []row
	// 每个项目取 updated_at 最大的画布；数据量小，直接取全部后在内存挑选
	DB.Model(&Canvas{}).Select("project_id, id").Where("project_id IN ?", ids).Order("updated_at desc, id desc").Scan(&rows)
	picked := map[int]int{}
	for _, r := range rows {
		if _, ok := picked[r.ProjectId]; !ok {
			picked[r.ProjectId] = r.Id
		}
	}
	for _, p := range list {
		p.CanvasId = picked[p.Id]
	}
}

// attachProjectCovers 列表没手设封面时，用项目里最近一张能看的画面填上（只改这次响应，不写库）。
// 优先图片或视频抽帧，再退到画布缩略图。还没有任何画面的项目保持空封面。
func attachProjectCovers(list []*Project) {
	need := make([]int, 0, len(list))
	expected := make(map[int]*Project, len(list))
	for _, p := range list {
		if p != nil && strings.TrimSpace(p.CoverUrl) == "" && p.Id > 0 {
			need = append(need, p.Id)
			expected[p.Id] = p
		}
	}
	if len(need) == 0 {
		return
	}
	best := map[int]coverCandidate{}
	collectAssetCovers(best, need, expected)
	for _, p := range list {
		if p == nil || strings.TrimSpace(p.CoverUrl) != "" {
			continue
		}
		if hit, ok := best[p.Id]; ok {
			p.CoverUrl = hit.url
		}
	}
	fillCanvasThumbCovers(list)
}

type coverCandidate struct {
	id  int
	url string
}

func considerCover(best map[int]coverCandidate, projectId, assetId int, typ, url, cover string) {
	if projectId <= 0 || assetId <= 0 {
		return
	}
	preview := ""
	switch typ {
	case AssetTypeImage:
		preview = strings.TrimSpace(url)
	case AssetTypeVideo:
		preview = strings.TrimSpace(cover)
	}
	if preview == "" {
		return
	}
	if cur, ok := best[projectId]; ok && cur.id >= assetId {
		return
	}
	best[projectId] = coverCandidate{id: assetId, url: preview}
}

// 封面与资产库共用来源校验。仅选同空间的可见来源或已收录素材，排除已过期结果。
// 选择最新 ID 与读取 URL 在一条 SQL 内完成，避免换空间后又按孤立 ID 取回另一空间的文件。
func collectAssetCovers(best map[int]coverCandidate, projectIds []int, expected map[int]*Project) {
	ranked := DB.Model(&Asset{}).Joins(assetOriginJoin).
		Select("src_id, src_owner, src_team, MAX(asset.id) AS candidate_id").
		Where("src_id IN ?", projectIds).
		Where("COALESCE(source_remove_reason,'') <> 'expired' AND (source_removed_at IS NULL OR COALESCE(library_category,'')<>'')").
		Where("COALESCE(purpose,'')<>'auxiliary'").
		Where("(type = ? AND url <> '') OR (type = ? AND cover_url <> '')", AssetTypeImage, AssetTypeVideo).
		Group("src_id, src_owner, src_team")
	var rows []struct {
		ProjectId, UserId, TeamId, Id int
		Type, Url, CoverUrl           string
	}
	if err := DB.Table("(?) AS candidate", ranked).
		Select("src_id AS project_id, src_owner AS user_id, src_team AS team_id, a.id, a.type, a.url, a.cover_url").
		Joins("JOIN asset a ON a.id=candidate.candidate_id").Scan(&rows).Error; err != nil {
		return
	}
	for _, r := range rows {
		if p := expected[r.ProjectId]; p == nil || p.UserId != r.UserId || p.TeamId != r.TeamId {
			continue
		}
		considerCover(best, r.ProjectId, r.Id, r.Type, r.Url, r.CoverUrl)
	}
}

func fillCanvasThumbCovers(list []*Project) {
	need := make([]int, 0, len(list))
	for _, p := range list {
		if p != nil && strings.TrimSpace(p.CoverUrl) == "" && p.Id > 0 {
			need = append(need, p.Id)
		}
	}
	if len(need) == 0 {
		return
	}
	type row struct {
		ProjectId      int
		UserId, TeamId int
		ThumbnailUrl   string
	}
	var rows []row
	if err := DB.Unscoped().Model(&Canvas{}).
		Select("canvas.project_id, canvas.user_id, p.team_id, canvas.thumbnail_url").
		Joins("JOIN project p ON p.id=canvas.project_id AND p.user_id=canvas.user_id").
		Where("canvas.project_id IN ? AND canvas.thumbnail_url <> ''", need).
		Order("canvas.updated_at desc, canvas.id desc").
		Scan(&rows).Error; err != nil {
		return
	}
	picked := map[int]row{}
	for _, r := range rows {
		if _, ok := picked[r.ProjectId]; !ok {
			picked[r.ProjectId] = r
		}
	}
	for _, p := range list {
		if p != nil && strings.TrimSpace(p.CoverUrl) == "" {
			if r, ok := picked[p.Id]; ok && r.UserId == p.UserId && r.TeamId == p.TeamId {
				p.CoverUrl = r.ThumbnailUrl
			}
		}
	}
}

// UpdateProjectFields 更新指定字段并刷新 updated_at。
func UpdateProjectFields(userId, id int, fields map[string]any) error {
	fields["updated_at"] = common.GetTimestamp()
	result := DB.Model(&Project{}).Where("id = ? AND user_id = ?", id, userId).Updates(fields)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// TouchProject 仅刷新项目 updated_at（画布保存时调用）。
func TouchProject(id int) {
	if id <= 0 {
		return
	}
	DB.Model(&Project{}).Where("id = ?", id).Update("updated_at", common.GetTimestamp())
}

type ProjectTrashPreview struct {
	Generated int64 `json:"generated"`
	Upload    int64 `json:"upload"`
}

// PreviewProjectTrash 由调用方校验项目管理权限，只统计随行选项影响的未收录记录。
func PreviewProjectTrash(ctx context.Context, owner, team, id int) (ProjectTrashPreview, error) {
	var preview ProjectTrashPreview
	if owner <= 0 || team < 0 || id <= 0 {
		return preview, ErrNotFound
	}
	q := DB.WithContext(ctx).Model(&Asset{}).Where(assetOriginID+" = ? AND user_id = ? AND team_id = ?", id, owner, team).
		Where("source_removed_at IS NULL AND COALESCE(library_category,'') = '' AND COALESCE(purpose,'') NOT IN ('project','auxiliary')")
	err := q.Select("COUNT(CASE WHEN source IN ? THEN 1 END) AS `generated`, COUNT(CASE WHEN source IN ? THEN 1 END) AS `upload`",
		LibrarySources(AssetSourceGenerated), LibrarySources(AssetSourceUpload)).
		Scan(&preview).Error
	return preview, err
}

// TrashProject 项目进回收站，级联其画布。
func TrashProject(userId, id int) error {
	return TrashProjectInSpace(userId, 0, userId, id, false)
}

func TrashProjectInSpace(actor, team, owner, id int, trashAssets bool) error {
	if actor <= 0 || owner <= 0 || team < 0 || id <= 0 {
		return ErrNotFound
	}
	return setProjectTrash(owner, id, projectTrashOptions{actor: actor, team: team, trashAssets: trashAssets}, nil)
}

// RestoreProject 仅联动本次项目移除的画布，历史无批次的画布仍可逐张恢复。
func RestoreProject(userId, id int) error {
	if userId <= 0 {
		return ErrNotFound
	}
	_, err := RestoreProjectSelection(userId, id, nil)
	return err
}

type RecoveryCanvas struct {
	Id        int            `json:"id"`
	Name      string         `json:"name"`
	DeletedAt gorm.DeletedAt `json:"deleted_at"`
}

type ProjectRecovery struct {
	CanvasIDs   []int            `json:"-"`
	Choices     []RecoveryCanvas `json:"canvases,omitempty"`
	Independent bool             `json:"independent,omitempty"`
	Restored    int64            `json:"restored"`
}

var ErrChooseCanvases = errors.New("旧项目没有删除批次，请选择要一起恢复的画布")

// 旧版没有记录哪些画布单独删除过，不按时间猜测删除意图。
func RestoreProjectSelection(owner, id int, ids []int) (ProjectRecovery, error) {
	return RestoreProjectInSpace(owner, 0, owner, id, ids)
}

func RestoreProjectInSpace(actor, team, owner, id int, ids []int) (ProjectRecovery, error) {
	return RestoreProjectWithChoices(actor, team, owner, id, ids, false)
}

func RestoreProjectWithChoices(actor, team, owner, id int, ids []int, chooseIndependent bool) (ProjectRecovery, error) {
	if actor <= 0 || owner <= 0 || team < 0 || id <= 0 {
		return ProjectRecovery{}, ErrNotFound
	}
	r := ProjectRecovery{CanvasIDs: ids}
	err := setProjectTrash(owner, id, projectTrashOptions{actor: actor, team: team, chooseIndependent: chooseIndependent}, &r)
	return r, err
}

type projectTrashOptions struct {
	actor, team       int
	trashAssets       bool
	chooseIndependent bool
}

func projectRestoreFields() map[string]any {
	return map[string]any{"deleted_at": nil, "trash_batch": "", "trash_assets": false, "trash_policy": 0, "trash_expires_at": 0}
}

// userId=0 仅允许管理端调用。保留 GORM Delete 回调中的旧作品保护。
func setProjectTrash(userId, id int, opts projectTrashOptions, recovery *ProjectRecovery) error {
	trash := recovery == nil
	var deadline int64
	if trash {
		policy, err := ReadRetentionPolicy()
		if err != nil {
			return err
		}
		deadline = common.GetTimestamp() + int64(policy.ProjectDays)*daySeconds
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		project := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id)
		canvases := tx.Model(&Canvas{}).Where("project_id = ?", id)
		if userId != 0 {
			// 切换空间、转移项目或撤销授权后，旧的预览不能用来修改项目。
			if opts.team > 0 {
				member, err := LockTeamMembership(tx, opts.team, opts.actor)
				if err != nil {
					return err
				}
				if member.EffectivePermission() == TeamPermViewer || (opts.actor != userId && member.EffectivePermission() != TeamPermAdmin) {
					return ErrNotFound
				}
			} else if opts.actor != userId {
				return ErrNotFound
			}
			project = project.Where("user_id = ? AND team_id = ?", userId, opts.team)
			canvases = canvases.Where("user_id = ?", userId)
		}
		if !trash {
			project = project.Unscoped().Where("deleted_at IS NOT NULL")
		}
		var p Project
		if err := project.First(&p).Error; err != nil {
			return wrapNotFound(err)
		}
		if trash {
			batch := common.GetRandomString(32)
			// 保留原始关联以便恢复。来源列表根据该批次的选择分组，不会级联删除资产。
			if err := tx.Model(&p).Updates(map[string]any{"trash_batch": batch, "trash_assets": opts.trashAssets, "trash_policy": projectTrashPolicy, "trash_expires_at": deadline}).Error; err != nil {
				return err
			}
			if err := tx.Delete(&p).Error; err != nil {
				return err
			}
			if err := canvases.Session(&gorm.Session{}).Updates(map[string]any{
				"trash_batch": batch, "share_enabled": false, "share_token": "",
			}).Error; err != nil {
				return err
			}
			return canvases.Where("trash_batch = ?", batch).Delete(&Canvas{}).Error
		}
		old := canvases.Unscoped().Where("deleted_at IS NOT NULL")
		if p.TrashBatch == "" {
			if !opts.chooseIndependent {
				old = old.Where("COALESCE(trash_batch,'') = ''")
			}
			old = old.Session(&gorm.Session{})
			if err := old.Select("id, name, deleted_at").Clauses(clause.Locking{Strength: "UPDATE"}).Order("id").Find(&recovery.Choices).Error; err != nil {
				return err
			}
			if len(recovery.Choices) > 0 && len(recovery.CanvasIDs) == 0 {
				return ErrChooseCanvases
			}
			old = old.Where("id IN ?", recovery.CanvasIDs)
		} else if opts.chooseIndependent {
			// 只额外恢复明确选中的旧批次或单删画布。空数组表示只恢复本批，省略则先返回选择。
			others := old.Session(&gorm.Session{}).Where("COALESCE(trash_batch,'') <> ?", p.TrashBatch)
			if err := others.Select("id, name, deleted_at").Clauses(clause.Locking{Strength: "UPDATE"}).Order("id").Find(&recovery.Choices).Error; err != nil {
				return err
			}
			if len(recovery.Choices) > 0 && recovery.CanvasIDs == nil {
				recovery.Independent = true
				return ErrChooseCanvases
			}
			allowed := make(map[int]bool, len(recovery.Choices))
			for _, c := range recovery.Choices {
				allowed[c.Id] = true
			}
			for _, id := range recovery.CanvasIDs {
				if !allowed[id] {
					return ErrNotFound
				}
				delete(allowed, id)
			}
			old = old.Where("(trash_batch = ? OR id IN ?)", p.TrashBatch, recovery.CanvasIDs)
		} else {
			if recovery.CanvasIDs != nil {
				return ErrNotFound
			}
			old = old.Where("trash_batch = ?", p.TrashBatch)
		}
		if err := tx.Unscoped().Model(&Project{}).Where("id = ?", p.Id).
			Updates(projectRestoreFields()).Error; err != nil {
			return err
		}
		res := old.Updates(canvasRestoreFields())
		if res.Error != nil {
			return res.Error
		}
		if p.TrashBatch == "" && int(res.RowsAffected) != len(recovery.CanvasIDs) {
			return ErrNotFound
		}
		recovery.Restored = res.RowsAffected
		recovery.Choices = nil
		return nil
	})
}

// ===== 管理端 =====

// GetAllProjectsAdmin 管理端列表；trashed: "" 全部 / "1" 正常 / "2" 回收站。
func GetAllProjectsAdmin(userId int, keyword, trashed string, pageInfo *common.PageInfo) (list []*Project, total int64, err error) {
	query := DB.Unscoped().Model(&Project{})
	switch trashed {
	case "1":
		query = query.Where("deleted_at IS NULL")
	case "2":
		query = query.Where("deleted_at IS NOT NULL")
	}
	if userId > 0 {
		query = query.Where("user_id = ?", userId)
	}
	if keyword != "" {
		query = query.Where("name LIKE ?", "%"+keyword+"%")
	}
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = query.Order("id desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	return list, total, err
}

// AdminTrashProject 管理端移入回收站（级联画布）。
func AdminTrashProject(id int) error {
	return setProjectTrash(0, id, projectTrashOptions{}, nil)
}

// AdminRestoreProject 管理端恢复。
func AdminRestoreProject(id int) error {
	_, err := AdminRestoreProjectSelection(id, nil)
	return err
}

func AdminRestoreProjectSelection(id int, ids []int) (ProjectRecovery, error) {
	r := ProjectRecovery{CanvasIDs: ids}
	err := setProjectTrash(0, id, projectTrashOptions{}, &r)
	return r, err
}

// GetTeamProjects 团队空间的项目（API.md 20）：team_id = 该团队的全部项目，不分作者。
func GetTeamProjects(teamId int, keyword string, pageInfo *common.PageInfo) (list []*Project, total int64, err error) {
	if teamId <= 0 {
		return []*Project{}, 0, nil
	}
	query := DB.Model(&Project{}).Where("team_id = ?", teamId)
	if keyword != "" {
		query = query.Where("name LIKE ?", "%"+keyword+"%")
	}
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = query.Order("updated_at desc, id desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	if err != nil {
		return nil, 0, err
	}
	// 卡片点开要进画布：和「我的项目」一样带上最近画布 id，否则前端只能开一张空白草稿
	attachLatestCanvas(list)
	attachProjectCovers(list)
	attachProjectOwners(list)
	return list, total, nil
}

// GetProjectById 按 id 取未进回收站的项目（不校验归属，调用方负责权限）。
func GetProjectById(id int) (*Project, error) {
	p := &Project{}
	if err := DB.Where("id = ?", id).First(p).Error; err != nil {
		return nil, wrapNotFound(err)
	}
	return p, nil
}

// MoveProjectToTeam 项目换空间（API.md 20）：改 project.team_id，并把作者在这个项目里的资产
// （上传到项目的、项目画布上生成的）一起改成同一空间，队友才能在团队里用到这些素材。
func MoveProjectToTeam(authorId, projectId, teamId int) error {
	_, err := ProjectMove(context.Background(), authorId, projectId, teamId, "", false)
	return err
}

// attachProjectOwners 填充所有者昵称。
func attachProjectOwners(list []*Project) {
	ids := []int{}
	for _, p := range list {
		ids = append(ids, p.UserId)
	}
	if len(ids) == 0 {
		return
	}
	type row struct {
		Id       int
		Nickname string
		Username string
	}
	rows := []row{}
	DB.Model(&User{}).Select("id, nickname, username").Where("id IN ?", ids).Find(&rows)
	names := map[int]string{}
	for _, r := range rows {
		if r.Nickname != "" {
			names[r.Id] = r.Nickname
		} else {
			names[r.Id] = r.Username
		}
	}
	for _, p := range list {
		p.OwnerNickname = names[p.UserId]
	}
}

// AttachProjectOwners 导出给团队空间列表 / 详情用。
func AttachProjectOwners(list []*Project) { attachProjectOwners(list) }

// AttachProjectOpenComments 一次 GROUP BY 填充未解决批注数，避免逐条查询。
func AttachProjectOpenComments(list []*Project) {
	ids := []int{}
	for _, p := range list {
		ids = append(ids, p.Id)
	}
	if len(ids) == 0 {
		return
	}
	type row struct {
		ProjectId int
		N         int
	}
	rows := []row{}
	DB.Model(&ProjectComment{}).
		Select("project_id, count(*) as n").
		Where("project_id IN ? AND resolved = 0", ids).
		Group("project_id").Find(&rows)
	counts := map[int]int{}
	for _, r := range rows {
		counts[r.ProjectId] = r.N
	}
	for _, p := range list {
		p.OpenComments = counts[p.Id]
	}
}

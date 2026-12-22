package model

import (
	"encoding/json"
	"errors"
	"strings"

	"easytv-api/common"

	"gorm.io/gorm"
)

// Canvas 画布：工作流草稿，graph 由前端 CanvasWorkspace 定义、后端透传。见 API.md 1.2。
type Canvas struct {
	CloneHints   string         `json:"-" gorm:"-"` // 仅供已冻结作品的做同款预览，不复制给用户
	FrozenWorks  int            `json:"-" gorm:"-"`
	Id           int            `json:"id" gorm:"comment:画布ID"`
	UserId       int            `json:"user_id" gorm:"index;comment:所有者用户ID"`
	ProjectId    int            `json:"project_id" gorm:"index;default:0;comment:所属项目ID"`
	Name         string         `json:"name" gorm:"type:varchar(100);comment:画布名"`
	Graph        string         `json:"-" gorm:"type:longtext;comment:画布 JSON（nodes/edges/viewport）"`
	Version      int            `json:"version" gorm:"default:1;comment:乐观锁版本"`
	ThumbnailUrl string         `json:"thumbnail_url" gorm:"type:varchar(500);default:'';comment:缩略图"`
	ShareEnabled bool           `json:"share_enabled" gorm:"default:false;comment:是否开启只读分享"`
	ShareToken   string         `json:"share_token" gorm:"type:varchar(32);default:'';index;comment:分享链接 token"`
	CreatedAt    int64          `json:"created_at" gorm:"bigint;comment:创建时间（Unix 秒）"`
	UpdatedAt    int64          `json:"updated_at" gorm:"bigint;comment:更新时间（Unix 秒）"`
	DeletedAt    gorm.DeletedAt `json:"deleted_at" gorm:"index;comment:回收站时间"`
	TrashBatch   string         `json:"-" gorm:"type:char(32);comment:所属项目级联移除批次"`
}

func (Canvas) TableName() string { return "canvas" }

// CanvasGraphMaxBytes graph JSON 上限（2 MB）。
const CanvasGraphMaxBytes = 2 * 1024 * 1024

// EmptyCanvasGraph 新建画布的默认 graph。
const EmptyCanvasGraph = `{"nodes":[],"edges":[],"viewport":{"x":0,"y":0,"zoom":1}}`

var ErrCanvasVersionConflict = errors.New("画布已在其他地方修改，请刷新后再保存")

// View 返回带 graph（解析为 JSON）的响应视图。
func (cv *Canvas) View(withGraph bool) map[string]any {
	view := map[string]any{
		"id":            cv.Id,
		"user_id":       cv.UserId,
		"project_id":    cv.ProjectId,
		"name":          cv.Name,
		"version":       cv.Version,
		"thumbnail_url": cv.ThumbnailUrl,
		"share_enabled": cv.ShareEnabled,
		"share_token":   cv.ShareToken,
		"created_at":    cv.CreatedAt,
		"updated_at":    cv.UpdatedAt,
	}
	if withGraph {
		graph := cv.Graph
		if graph == "" {
			graph = EmptyCanvasGraph
		}
		view["graph"] = json.RawMessage(graph)
	}
	return view
}

// Insert 创建画布。
func (cv *Canvas) Insert() error {
	now := common.GetTimestamp()
	cv.CreatedAt = now
	cv.UpdatedAt = now
	if cv.Version == 0 {
		cv.Version = 1
	}
	if cv.Graph == "" {
		cv.Graph = EmptyCanvasGraph
	}
	return DB.Create(cv).Error
}

// GetUserCanvas 按用户 + ID 查询（不含回收站）。
func GetUserCanvas(userId, id int) (*Canvas, error) {
	cv := &Canvas{}
	if err := DB.Where("id = ? AND user_id = ?", id, userId).First(cv).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return cv, nil
}

// GetCanvasById 按 id 取未进回收站的画布（不校验所有者，调用方负责权限）。
func GetCanvasById(id int) (*Canvas, error) {
	cv := &Canvas{}
	if err := DB.Where("id = ?", id).First(cv).Error; err != nil {
		return nil, wrapNotFound(err)
	}
	return cv, nil
}

// GetUserCanvases 用户画布列表（不含 graph）。projectId 为 0 查全部。
func GetUserCanvases(userId, projectId int, pageInfo *common.PageInfo) (list []*Canvas, total int64, err error) {
	query := DB.Model(&Canvas{}).Where("user_id = ?", userId)
	if projectId > 0 {
		query = query.Where("project_id = ?", projectId)
	}
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = query.Omit("graph").Order("updated_at desc, id desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	return list, total, err
}

// GetProjectCanvases 项目下全部画布（不含 graph）。
func GetProjectCanvases(userId, projectId int) (list []*Canvas, err error) {
	err = DB.Model(&Canvas{}).Omit("graph").
		Where("user_id = ? AND project_id = ?", userId, projectId).
		Order("updated_at desc, id desc").Find(&list).Error
	return list, err
}

// SaveCanvasDraft 页面保存常常带上原画布名。只有作者确实改名时才尝试联动项目名。
func SaveCanvasDraft(actorId int, cv *Canvas, version int, fields map[string]any, source, note string) (newVersion int, updatedAt int64, err error) {
	name, _ := fields["name"].(string)
	renameProject := cv.ProjectId > 0 && actorId == cv.UserId && name != "" && name != cv.Name
	// 与项目移动保持相同锁序。只同步仍与原画布同名的单画布项目，避免覆盖
	// 独立改过的项目名（含仅大小写不同）。画布乐观锁冲突时项目更新一并回滚。
	err = DB.Transaction(func(tx *gorm.DB) error {
		if renameProject {
			projectName := gorm.Expr(`CASE WHEN CAST(name AS BINARY) = ?
			AND NOT EXISTS (SELECT 1 FROM canvas WHERE project_id = ? AND id <> ? AND deleted_at IS NULL)
			THEN ? ELSE name END`, cv.Name, cv.ProjectId, cv.Id, name)
			if err := tx.Model(&Project{}).Where("id = ? AND user_id = ?", cv.ProjectId, actorId).
				Updates(map[string]any{"name": projectName, "updated_at": common.GetTimestamp()}).Error; err != nil {
				return err
			}
		}
		var saveErr error
		newVersion, updatedAt, saveErr = saveCanvasTx(tx, cv.UserId, cv.Id, version, fields, &cv.FrozenWorks)
		if saveErr != nil {
			return saveErr
		}
		// 主画布、历史版本和两处文件引用同事务提交。版本登记失败时保留原画布。
		if graph, ok := fields["graph"].(string); ok {
			if name == "" {
				name = cv.Name
			}
			return snapshotCanvasTx(tx, cv.UserId, cv.Id, newVersion, name, graph, source, note)
		}
		return nil
	})
	if err == nil && !renameProject {
		TouchProject(cv.ProjectId)
	}
	return
}

// SaveCanvas 乐观锁保存：version 匹配才更新并 +1。fields 中可含 name/graph/thumbnail_url。
func SaveCanvas(userId, id, version int, fields map[string]any) (newVersion int, updatedAt int64, err error) {
	return saveCanvas(userId, id, version, fields, nil)
}

func saveCanvas(userId, id, version int, fields map[string]any, frozen *int) (newVersion int, updatedAt int64, err error) {
	err = DB.Transaction(func(tx *gorm.DB) error {
		var e error
		newVersion, updatedAt, e = saveCanvasTx(tx, userId, id, version, fields, frozen)
		return e
	})
	return
}

func saveCanvasTx(tx *gorm.DB, userId, id, version int, fields map[string]any, frozen *int) (newVersion int, updatedAt int64, err error) {
	count, err := freezeBeforeCanvasEdit(tx, userId, id, version, fields)
	if err != nil {
		return 0, 0, err
	}
	if frozen != nil {
		*frozen = count
	}
	updatedAt = common.GetTimestamp()
	fields["updated_at"] = updatedAt
	fields["version"] = gorm.Expr("version + 1")
	result := tx.Model(&Canvas{}).
		Where("id = ? AND user_id = ? AND version = ?", id, userId, version).
		Updates(fields)
	if result.Error != nil {
		return 0, 0, result.Error
	}
	if result.RowsAffected == 0 {
		// 区分：不存在 vs 版本冲突
		var count int64
		tx.Model(&Canvas{}).Where("id = ? AND user_id = ?", id, userId).Count(&count)
		if count == 0 {
			return 0, 0, ErrNotFound
		}
		return 0, 0, ErrCanvasVersionConflict
	}
	return version + 1, updatedAt, nil
}

// TrashCanvas 画布进回收站。
func TrashCanvas(userId, id int) error {
	result := DB.Where("id = ? AND user_id = ?", id, userId).Delete(&Canvas{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// GetAllCanvases 管理端列表（不含 graph）。
func GetAllCanvases(userId, projectId int, pageInfo *common.PageInfo) (list []*Canvas, total int64, err error) {
	query := DB.Model(&Canvas{})
	if userId > 0 {
		query = query.Where("user_id = ?", userId)
	}
	if projectId > 0 {
		query = query.Where("project_id = ?", projectId)
	}
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = query.Omit("graph").Order("id desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	return list, total, err
}

// NodeCount 解析 graph 统计节点数（管理端列表用）。
func (cv *Canvas) NodeCount() int {
	if cv.Graph == "" {
		return 0
	}
	var probe struct {
		Nodes []json.RawMessage `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(cv.Graph), &probe); err != nil {
		return 0
	}
	return len(probe.Nodes)
}

// ===== 管理端 =====

// GetAllCanvasesAdmin 管理端列表（含 graph 以统计节点数）；trashed: "" 全部 / "1" 正常 / "2" 回收站。
func GetAllCanvasesAdmin(userId, projectId int, keyword, trashed string, pageInfo *common.PageInfo) (list []*Canvas, total int64, err error) {
	query := DB.Unscoped().Model(&Canvas{})
	switch trashed {
	case "1":
		query = query.Where("deleted_at IS NULL")
	case "2":
		query = query.Where("deleted_at IS NOT NULL")
	}
	if userId > 0 {
		query = query.Where("user_id = ?", userId)
	}
	if projectId > 0 {
		query = query.Where("project_id = ?", projectId)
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

// AdminTrashCanvas 管理端移入回收站。
func AdminTrashCanvas(id int) error {
	result := DB.Where("id = ?", id).Delete(&Canvas{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// 即使历史回收站行仍保留分享状态，恢复也不会重新开放旧链接。
func canvasRestoreFields() map[string]any {
	return map[string]any{"deleted_at": nil, "trash_batch": "", "share_enabled": false, "share_token": ""}
}

// AdminRestoreCanvas 管理端恢复。
func AdminRestoreCanvas(id int) error {
	result := DB.Unscoped().Model(&Canvas{}).Where("id = ? AND deleted_at IS NOT NULL", id).Updates(canvasRestoreFields())
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func AdminDeleteCanvas(id int) error { return ErrPurgePaused }

// GetUserTrashCanvases 用户回收站画布（不含 graph）。
func GetUserTrashCanvases(userId int, pageInfo *common.PageInfo) (list []*Canvas, total int64, err error) {
	query := DB.Unscoped().Model(&Canvas{}).Where("user_id = ? AND deleted_at IS NOT NULL", userId)
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = query.Omit("graph").Order("deleted_at desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	return list, total, err
}

// RestoreCanvas 用户恢复画布；所属项目若在回收站也一并恢复。
func RestoreCanvas(userId, id int) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		cv := &Canvas{}
		if err := tx.Unscoped().Where("id = ? AND user_id = ? AND deleted_at IS NOT NULL", id, userId).First(cv).Error; err != nil {
			return ErrNotFound
		}
		if cv.ProjectId > 0 {
			if err := tx.Unscoped().Model(&Project{}).Where("id = ? AND user_id = ? AND deleted_at IS NOT NULL", cv.ProjectId, userId).
				Updates(map[string]any{"deleted_at": nil, "trash_batch": "", "trash_policy": 0, "trash_expires_at": 0}).Error; err != nil {
				return err
			}
		}
		result := tx.Unscoped().Model(&Canvas{}).Where("id = ? AND user_id = ? AND deleted_at IS NOT NULL", id, userId).Updates(canvasRestoreFields())
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrNotFound
		}
		return nil
	})
}

// ===== 只读分享（API.md 1.2.2）=====

// SetCanvasShare 开启 / 关闭分享；首次开启生成 token，关闭后 token 保留但链接失效。
func SetCanvasShare(userId, id int, enabled bool) (*Canvas, error) {
	cv, err := GetUserCanvas(userId, id)
	if err != nil {
		return nil, err
	}
	fields := map[string]any{"share_enabled": enabled, "updated_at": common.GetTimestamp()}
	if enabled && cv.ShareToken == "" {
		cv.ShareToken = common.GetRandomString(24)
		fields["share_token"] = cv.ShareToken
	}
	if err := DB.Model(&Canvas{}).Where("id = ?", id).Updates(fields).Error; err != nil {
		return nil, err
	}
	cv.ShareEnabled = enabled
	return cv, nil
}

// GetSharedCanvas 按分享 token 取画布（必须已开启分享、未进回收站）。
func GetSharedCanvas(token string) (*Canvas, error) {
	if len(token) < 8 {
		return nil, ErrNotFound
	}
	cv := &Canvas{}
	if err := DB.Where("share_token = ? AND share_enabled = ?", token, true).First(cv).Error; err != nil {
		return nil, wrapNotFound(err)
	}
	return cv, nil
}

// SanitizeSharedGraph 去掉与分享者账号绑定的字段（任务状态、资产 ID），保留节点内容、提示词与媒体地址。
func SanitizeSharedGraph(graph string) string {
	if graph == "" {
		return EmptyCanvasGraph
	}
	var g map[string]any
	if err := json.Unmarshal([]byte(graph), &g); err != nil {
		return EmptyCanvasGraph
	}
	nodes, _ := g["nodes"].([]any)
	for _, raw := range nodes {
		node, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		delete(node, "selected")
		data, ok := node["data"].(map[string]any)
		if !ok {
			continue
		}
		for _, k := range []string{"taskId", "taskStatus", "taskProgress", "taskError", "subjectIds"} {
			delete(data, k)
		}
		stripAssetRefs(data)
	}
	out, err := json.Marshal(g)
	if err != nil {
		return EmptyCanvasGraph
	}
	return string(out)
}

// stripAssetRefs 递归删掉资产 ID 引用（assetId / refAssetId / styleAssetId / refItems[].assetId / 导演台场景里的…）。
// 这些 ID 属于原作者，复制过去一生成就会被「输入素材不存在」拒绝；媒体地址保留，用户能看到原素材并重新选入。
func stripAssetRefs(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			key := strings.ToLower(strings.ReplaceAll(k, "_", ""))
			if strings.HasSuffix(key, "assetid") || strings.HasSuffix(key, "assetids") || strings.HasSuffix(key, "subjectid") || strings.HasSuffix(key, "subjectids") {
				delete(x, k)
				continue
			}
			stripAssetRefs(child)
		}
	case []any:
		for _, child := range x {
			stripAssetRefs(child)
		}
	}
}

// CanvasGraph 删除或恢复项目时要带着的画布图。
type CanvasGraph struct {
	UserId int
	Graph  string
}

// CanvasGraphsByProject 取出项目下的画布图。userId>0 只取该作者的；unscoped 连回收站里的一起取。
func CanvasGraphsByProject(projectId, userId int, unscoped bool) ([]CanvasGraph, error) {
	if projectId <= 0 {
		return nil, nil
	}
	q := DB.Model(&Canvas{}).Select("user_id, graph").Where("project_id = ?", projectId)
	if unscoped {
		q = DB.Unscoped().Model(&Canvas{}).Select("user_id, graph").Where("project_id = ?", projectId)
	}
	if userId > 0 {
		q = q.Where("user_id = ?", userId)
	}
	var rows []CanvasGraph
	err := q.Find(&rows).Error
	return rows, err
}

// CanvasGraphById 取一张画布的图。unscoped 时回收站里的也能取到。
func CanvasGraphById(id int, unscoped bool) (*CanvasGraph, error) {
	q := DB.Model(&Canvas{}).Select("user_id, graph").Where("id = ?", id)
	if unscoped {
		q = DB.Unscoped().Model(&Canvas{}).Select("user_id, graph").Where("id = ?", id)
	}
	row := &CanvasGraph{}
	if err := q.Take(row).Error; err != nil {
		return nil, wrapNotFound(err)
	}
	return row, nil
}

// CopySharedCanvas 把分享的画布复制成当前用户的新项目 + 画布。
func CopySharedCanvas(userId int, src *Canvas) (*Canvas, error) {
	return CopyCanvasToUser(userId, src, "副本 · "+src.Name, "从分享链接复制", 0)
}

// CopyCanvasToUser 把画布 graph 去敏后复制成 userId 的新项目 + 画布（分享复制与做同款共用）。
// name 为新项目 / 画布名（空取「未命名草稿」，超长截断），projectDesc 记来源。
// sourceWorkId 仅做同款传入被复制的作品 ID，分享复制传 0。
func CopyCanvasToUser(userId int, src *Canvas, name, projectDesc string, sourceWorkId int) (*Canvas, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "副本 ·" || name == "同款 ·" {
		name = "未命名草稿"
	}
	if len([]rune(name)) > 96 {
		name = string([]rune(name)[:96])
	}
	var cv Canvas
	err := DB.Transaction(func(tx *gorm.DB) error {
		graph, err := copySharedMedia(tx, userId, src, sourceWorkId)
		if err != nil {
			return err
		}
		now := common.GetTimestamp()
		p := &Project{UserId: userId, Name: name, Description: projectDesc, SourceWorkId: sourceWorkId, Status: ProjectStatusNormal, CreatedAt: now, UpdatedAt: now}
		if err := tx.Create(p).Error; err != nil {
			return err
		}
		cv = Canvas{UserId: userId, ProjectId: p.Id, Name: name, Graph: graph, Version: 1, CreatedAt: now, UpdatedAt: now}
		return tx.Create(&cv).Error
	})
	if err != nil {
		return nil, err
	}
	return &cv, nil
}

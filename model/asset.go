package model

import (
	"errors"
	"strings"

	"easytv-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Asset 资产：用户上传的素材与生成任务的产物。见 API.md 1.3。
type Asset struct {
	OriginProjectId    int    `json:"origin_project_id" gorm:"index;default:0"`
	OriginProjectName  string `json:"origin_project_name,omitempty" gorm:"size:200"`
	SourceExpiresAt    int64  `json:"source_expires_at,omitempty" gorm:"index;default:0"`
	ExpiryNotifiedAt   int64  `json:"-" gorm:"default:0"`
	SourceRemoveReason string `json:"source_remove_reason,omitempty" gorm:"size:24"`
	LastUnreferencedAt int64  `json:"-" gorm:"default:0"`
	RetentionPolicy    int    `json:"-" gorm:"default:0;index"`
	ProjectState       string `json:"project_state,omitempty" gorm:"-"`
	ProjectRecovering  bool   `json:"project_recovering,omitempty" gorm:"-"`
	RetentionStatus    string `json:"retention_status,omitempty" gorm:"-"`
	Protected          bool   `json:"protected" gorm:"-"`
	InUse              bool   `json:"in_use" gorm:"-"`

	OutputKey    *string `json:"-" gorm:"type:char(64);uniqueIndex;default:null"`
	FileId       int     `json:"-" gorm:"index;default:null"`
	CoverFileId  int     `json:"-" gorm:"index;default:null"`
	Id           int     `json:"id" gorm:"comment:资产ID"`
	UserId       int     `json:"user_id" gorm:"index;comment:所有者用户ID"`
	ProjectId    int     `json:"project_id" gorm:"index;default:0;comment:所属项目ID（可 0）"`
	TeamId       int     `json:"team_id" gorm:"index;default:0;comment:所属团队空间ID（0 个人空间，API.md 20）"`
	Type         string  `json:"type" gorm:"type:varchar(20);index;comment:类型：image/video/audio/text/other"`
	Name         string  `json:"name" gorm:"type:varchar(200);comment:文件名"`
	OriginalName string  `json:"original_name,omitempty" gorm:"size:200;default:''"`
	NameManual   bool    `json:"name_manual,omitempty" gorm:"default:false"`
	NodeCanvasId int     `json:"node_canvas_id,omitempty" gorm:"index:idx_asset_node,priority:1;default:0"`
	NodeKey      string  `json:"node_key,omitempty" gorm:"size:64;index:idx_asset_node,priority:2;default:''"`
	NodeVersion  int     `json:"node_version,omitempty" gorm:"default:0"`
	NodeBase     string  `json:"node_base,omitempty" gorm:"size:64;default:''"`
	NodeName     string  `json:"node_name,omitempty" gorm:"size:64;default:''"`
	VersionCount int     `json:"version_count,omitempty" gorm:"-"`
	Url          string  `json:"url" gorm:"type:varchar(1000);comment:访问地址"`
	CoverUrl     string  `json:"cover_url" gorm:"type:varchar(1000);default:'';comment:封面（视频自动抽帧）"`
	StorageKey   string  `json:"storage_key" gorm:"type:varchar(500);default:'';comment:存储路径"`
	Mime         string  `json:"mime" gorm:"type:varchar(100);default:'';comment:MIME"`
	Size         int64   `json:"size" gorm:"default:0;comment:字节数"`
	Width        int     `json:"width" gorm:"default:0;comment:宽（图片/视频）"`
	Height       int     `json:"height" gorm:"default:0;comment:高（图片/视频）"`
	Duration     float64 `json:"duration" gorm:"default:0;comment:时长秒（音视频）"`
	Source       string  `json:"source" gorm:"type:varchar(20);default:'upload';comment:来源：upload/generated"`
	// 来源保留生产方式。用途随跨空间副本传递，收录分类只属于当前空间中的这条记录。
	Purpose         string `json:"purpose,omitempty" gorm:"type:varchar(16);default:null"`
	LibraryCategory string `json:"library_category,omitempty" gorm:"type:varchar(20);default:null"`
	// SourceRemovedAt 仅移除上传/生成记录，不能用 DeletedAt 表示，否则画布和任务将无法按 ID 读取。
	SourceRemovedAt  int64  `json:"source_removed_at,omitempty" gorm:"index;default:null"`
	RecycleAfter     int64  `json:"-" gorm:"index;default:null"`
	MediaPurgeProof  string `json:"-" gorm:"type:char(64);default:null"`
	MediaReviewedAt  int64  `json:"-" gorm:"default:null"`
	StorageCheck     string `json:"-" gorm:"size:32;default:null"`
	StorageCheckedAt int64  `json:"-" gorm:"index;default:null"`
	StorageRetryAt   int64  `json:"-" gorm:"index;default:null"`
	TaskId           int    `json:"task_id" gorm:"default:0;comment:产物来源任务ID"`
	// ImportFrom 跨空间引入（API.md 36.1）时的源资产 id：同一资产在同一空间只复制一行
	ImportFrom int            `json:"import_from,omitempty" gorm:"default:0;index;comment:跨空间引入的源资产ID"`
	CreatedAt  int64          `json:"created_at" gorm:"bigint;comment:创建时间（Unix 秒）"`
	DeletedAt  gorm.DeletedAt `json:"deleted_at" gorm:"index;comment:删除时间"`
}

func (Asset) TableName() string { return "asset" }

const (
	AssetTypeImage = "image"
	AssetTypeVideo = "video"
	AssetTypeAudio = "audio"
	AssetTypeText  = "text"
	AssetTypeOther = "other"

	AssetSourceUpload    = "upload"
	AssetSourceGenerated = "generated"
	// AssetSourceMedia 媒体工具（API.md 23）本地处理产物：裁切 / 截取 / 分离 / 抽帧。
	AssetSourceMedia = "media"
	// AssetSourceImport 从别的空间引入的副本行（API.md 36.1）：同一文件地址，不重传、不占额度
	AssetSourceImport = "import"
)

// LibrarySources 资产页两个桶，对齐画布产品的常见分法：
// 生成历史放模型产出和成片导出；上传放用户自己传的和从别的空间引进的副本。
// 裁切、抽帧、蒙版是加工文件，不进这两个桶。显式查其它 source 时返回 nil，按原值精确过滤。
func LibrarySources(bucket string) []string {
	switch bucket {
	case AssetSourceGenerated:
		return []string{AssetSourceGenerated, AssetSourceCompose}
	case AssetSourceUpload:
		return []string{AssetSourceUpload, AssetSourceImport}
	default:
		return nil
	}
}

// AssetTypeFromMime 按 MIME 推断资产类型。
func AssetTypeFromMime(mime string) string {
	mime = strings.ToLower(mime)
	switch {
	case strings.HasPrefix(mime, "image/"):
		return AssetTypeImage
	case strings.HasPrefix(mime, "video/"):
		return AssetTypeVideo
	case strings.HasPrefix(mime, "audio/"):
		return AssetTypeAudio
	case strings.HasPrefix(mime, "text/"):
		return AssetTypeText
	default:
		return AssetTypeOther
	}
}

// IsValidAssetType 校验类型过滤参数。
func IsValidAssetType(t string) bool {
	switch t {
	case AssetTypeImage, AssetTypeVideo, AssetTypeAudio, AssetTypeText, AssetTypeOther:
		return true
	}
	return false
}

// Insert 创建资产。
func (a *Asset) Insert() error {
	return a.InsertTx(DB)
}

// InsertTx 在调用方事务里入库（生成产物要和任务置成功一起提交）。
func (a *Asset) InsertTx(tx *gorm.DB) error {
	a.CreatedAt = common.GetTimestamp()
	if a.Source == "" {
		a.Source = AssetSourceUpload
	}
	CurrentRetentionPolicy().initialize(a)
	return tx.Create(a).Error
}

// SetAssetCover 写入视频资产封面（抽帧结果）。
func SetAssetCover(id int, coverUrl string) error {
	return DB.Model(&Asset{}).Where("id = ?", id).Update("cover_url", coverUrl).Error
}

// SetAssetMediaInfo 写入音视频时长与画面尺寸（ffprobe 结果）。
func SetAssetMediaInfo(id int, duration float64, width, height int) error {
	return DB.Model(&Asset{}).Where("id = ?", id).Updates(map[string]any{"duration": duration, "width": width, "height": height}).Error
}

// GetVideoAssetsWithoutCover 没有封面的视频资产（回填用，只取绝对地址）。
func GetVideoAssetsWithoutCover(limit int) ([]*Asset, error) {
	var list []*Asset
	err := DB.Where("type = ? AND cover_url = '' AND url LIKE 'http%'", AssetTypeVideo).Order("id ASC").Limit(limit).Find(&list).Error
	return list, err
}

// GetAssetsWithoutSize 没记大小的资产（生成产物早期没写 Size，存储配额按它求和，回填用）。
func GetAssetsWithoutSize(afterId, limit int) ([]*Asset, error) {
	var list []*Asset
	err := DB.Where("id > ? AND size = 0 AND url <> ''", afterId).Order("id ASC").Limit(limit).Find(&list).Error
	return list, err
}

// SetAssetSize 写入资产字节数。
func SetAssetSize(id int, size int64) error {
	return DB.Model(&Asset{}).Where("id = ?", id).Update("size", size).Error
}

// GetUserAssetsByIds 按用户批量取未删除资产，返回 id → 资产。
func GetUserAssetsByIds(userId int, ids []int) map[int]*Asset {
	out := map[int]*Asset{}
	if len(ids) == 0 {
		return out
	}
	var list []*Asset
	DB.Where("user_id = ? AND id IN ?", userId, ids).Find(&list)
	for _, a := range list {
		out[a.Id] = a
	}
	return out
}

// GetAssetsByIdsForUsers 按一组用户批量取未删除资产（画布上可能混着作者与队友的产物）。
func GetAssetsByIdsForUsers(userIds []int, ids []int) map[int]*Asset {
	out := map[int]*Asset{}
	if len(ids) == 0 || len(userIds) == 0 {
		return out
	}
	var list []*Asset
	DB.Where("user_id IN ? AND id IN ?", userIds, ids).Find(&list)
	for _, a := range list {
		out[a.Id] = a
	}
	return out
}

// GetUserAsset 按用户 + ID 查询。
func GetUserAsset(userId, id int) (*Asset, error) {
	a := &Asset{}
	if err := DB.Where("id = ? AND user_id = ?", id, userId).First(a).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return a, nil
}

// 资产在团队中可共同浏览，改名、查看引用、移除记录等操作只允许本人。
func ownedSpaceAssets(userId, teamId int) *gorm.DB {
	return DB.Model(&Asset{}).Where("user_id = ? AND team_id = ?", userId, teamId)
}

func RequireOwnedSpaceAsset(userId, teamId, id int) error {
	return wrapNotFound(ownedSpaceAssets(userId, teamId).Select("id").First(&Asset{}, id).Error)
}

func RenameAsset(userId, teamId, id int, name string) error {
	// MySQL 单表更新从左至右求值，先记原名。
	result := ownedSpaceAssets(userId, teamId).Where("id = ?", id).Clauses(clause.Set{
		{Column: clause.Column{Name: "original_name"}, Value: gorm.Expr("COALESCE(NULLIF(original_name,''),asset.name)")},
		{Column: clause.Column{Name: "name_manual"}, Value: true},
		{Column: clause.Column{Name: "name"}, Value: name},
	}).Updates(map[string]any{})
	if result.Error == nil && result.RowsAffected == 0 {
		// MySQL 写入相同名称不计作修改。
		return RequireOwnedSpaceAsset(userId, teamId, id)
	}
	return result.Error
}

// AssetFilter 资产列表过滤条件。
type AssetFilter struct {
	ProjectState    string
	Retention       string
	UserId          int
	ProjectId       int
	Unassigned      bool
	Sort            string
	Type            string
	Source          string
	LibraryCategory string
	Keyword         string
	GroupVersions   bool
	VersionsOf      int
	AliasIDs        []int
	// 用户侧空间（API.md 20）：Space=true 时 TeamId=0 只取 team_id=0（配合 UserId），TeamId>0 取该团队全部资产（忽略 UserId）
	Space  bool
	TeamId int
}

// inAssetLibrarySpace 限制素材和关联项目在同一可见空间。
func inAssetLibrarySpace(db *gorm.DB, userId, teamId int) *gorm.DB {
	if teamId > 0 {
		return db.Where("team_id = ?", teamId)
	}
	return db.Where("user_id = ? AND team_id = 0", userId)
}

// 列表和分组共享完全一致的空间、来源、归属、关键词与保留状态条件。
func assetListQuery(filter AssetFilter) *gorm.DB {
	query := DB.Model(&Asset{}).Joins(assetOriginJoin)
	if filter.Space {
		query = inAssetLibrarySpace(query, filter.UserId, filter.TeamId)
	} else if filter.UserId > 0 {
		query = query.Where("user_id = ?", filter.UserId)
	}
	if filter.ProjectId > 0 {
		query = query.Where("src_id = ? AND src_deleted IS NULL", filter.ProjectId)
	}
	if filter.Type != "" {
		query = query.Where("type = ?", filter.Type)
	}
	if filter.IsLibrary() {
		query = query.Where("library_category <> '' AND COALESCE(purpose, '') <> 'auxiliary'")
		if filter.LibraryCategory != "" {
			query = query.Where("library_category = ?", filter.LibraryCategory)
		}
	} else if filter.Retention == "expired" {
		query = query.Where("source_remove_reason='expired' AND source_removed_at>0 AND source IN ?", LibrarySources(filter.Source))
	} else {
		query = assetSourceRows(query, filter.Source)
	}
	query = filterLifecycle(query, filter)
	if filter.Keyword != "" {
		like := "%" + filter.Keyword + "%"
		// 团队成员共享产物，但不能通过关键词探查其他成员的任务提示词。
		tasks := DB.Model(&GenerationTask{}).Select("id").
			Where("user_id = ? AND team_id = ? AND (prompt LIKE ? OR model LIKE ? OR task_no LIKE ?)", filter.UserId, filter.TeamId, like, like, like)
		query = query.Where("(name LIKE ? OR original_name LIKE ? OR node_name LIKE ? OR src_name LIKE ? OR (project_id=0 AND user_id=? AND origin_project_name LIKE ?) OR task_id IN (?) OR asset.id IN ?)", like, like, like, like, filter.UserId, like, tasks, filter.AliasIDs)
	}
	return query
}

func GetAssets(filter AssetFilter, pageInfo *common.PageInfo) (list []*Asset, total int64, err error) {
	query := assetListQuery(filter)
	var counts map[int]int
	if filter.GroupVersions {
		counts, total, err = versionPage(filter, pageInfo)
		if err != nil || len(counts) == 0 {
			return []*Asset{}, total, err
		}
		ids := make([]int, 0, len(counts))
		for id := range counts {
			ids = append(ids, id)
		}
		query = query.Where("asset.id IN ?", ids)
	} else {
		if filter.VersionsOf > 0 {
			var ref Asset
			if e := assetListQuery(filter).Select("asset.node_canvas_id,asset.node_key,asset.type").Where("asset.id=? AND node_version>0", filter.VersionsOf).Take(&ref).Error; e != nil {
				return nil, 0, wrapNotFound(e)
			}
			query = query.Where("node_canvas_id=? AND BINARY node_key=? AND type=?", ref.NodeCanvasId, ref.NodeKey, ref.Type)
		}
		if err = query.Count(&total).Error; err != nil {
			return nil, 0, err
		}
		query = query.Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx())
	}
	order := "created_at desc, id desc"
	switch filter.Sort {
	case "oldest":
		order = "created_at asc, id asc"
	case "largest":
		order = "size desc, id desc"
	case "smallest":
		order = "size asc, id desc"
	}
	var rows []assetListRow
	if err = query.Select("asset.*, src_name, src_id, src_deleted IS NOT NULL AS recovering, " + assetGroupKey + " AS bucket").
		Order(order).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	list = make([]*Asset, 0, len(rows))
	for i := range rows {
		rows[i].VersionCount = counts[rows[i].Id]
		list = append(list, rows[i].displayAsset(filter.UserId))
	}
	if err := decorateLifecycle(list, filter); err != nil {
		return nil, 0, err
	}
	return list, total, nil
}

// DeleteUserAsset 兼容旧软删除的引用保护。前台移除记录由 RemoveAssetRecords 处理。
func DeleteUserAsset(userId, teamId, id int) error {
	if userId <= 0 {
		return ErrNotFound
	}
	return trashOneAsset(userId, teamId, id)
}

// ===== 管理端 =====

// GetAssetsAdmin 管理端列表，兼容旧状态筛选（1 正常，2 历史软删除）。
func GetAssetsAdmin(filter AssetFilter, trashed string, pageInfo *common.PageInfo) (list []*Asset, total int64, err error) {
	query := DB.Unscoped().Model(&Asset{})
	switch trashed {
	case "1":
		query = query.Where("deleted_at IS NULL")
	case "2":
		query = query.Where("deleted_at IS NOT NULL")
	}
	if filter.UserId > 0 {
		query = query.Where("user_id = ?", filter.UserId)
	}
	if filter.Type != "" {
		query = query.Where("type = ?", filter.Type)
	}
	if filter.Source != "" {
		query = query.Where("source = ?", filter.Source)
	}
	if filter.Keyword != "" {
		query = query.Where("name LIKE ?", "%"+filter.Keyword+"%")
	}
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = query.Order("id desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	return list, total, err
}

// GetAssetByIdUnscoped 管理端按 ID 查询（含回收站）。
func GetAssetByIdUnscoped(id int) (*Asset, error) {
	a := &Asset{}
	if err := DB.Unscoped().Where("id = ?", id).First(a).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return a, nil
}

// AdminTrashAsset 管理员同样不能强制移除仍有旧业务依赖的记录。
func AdminTrashAsset(id int) error { return trashOneAsset(0, 0, id) }

// GetUserTrashAssets 仅查询历史软删除记录，不包含已移除的来源记录。
func GetUserTrashAssets(userId, teamId int, source string, pageInfo *common.PageInfo) (list []*Asset, total int64, err error) {
	query := visibleAssets(ownedSpaceAssets(userId, teamId).Unscoped().Where("deleted_at IS NOT NULL"))
	if source == AssetLibrary {
		query = query.Where("library_category <> ''")
	} else if sources := LibrarySources(source); sources != nil {
		query = query.Where("source IN ?", sources)
		if source == AssetSourceUpload {
			query = query.Where("COALESCE(purpose,'') <> 'project'")
		}
	} else if source != "" {
		query = query.Where("source = ?", source)
	}
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = query.Order("deleted_at desc, id desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	return list, total, err
}

// RestoreAsset 用户恢复资产。
func RestoreAsset(userId, teamId, id int) error {
	result := ownedSpaceAssets(userId, teamId).Unscoped().Where("id = ? AND deleted_at IS NOT NULL", id).Update("deleted_at", nil)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// assetUrlStillReferenced 除 exceptId 外是否还有资产行用着这个地址。
// 回收站里的行也算：它还能被恢复，文件删了恢复回来就是裂图。
func assetUrlStillReferenced(url string, exceptId int) bool {
	if url == "" {
		return false
	}
	var n int64
	if err := DB.Unscoped().Model(&Asset{}).Where("url = ? AND id <> ?", url, exceptId).Count(&n).Error; err != nil {
		return true
	}
	return n > 0
}

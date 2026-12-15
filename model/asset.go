package model

import (
	"errors"
	"strings"

	"easytv-api/common"

	"gorm.io/gorm"
)

// Asset 资产：用户上传的素材与生成任务的产物。见 API.md 1.3。
type Asset struct {
	Id         int     `json:"id" gorm:"comment:资产ID"`
	UserId     int     `json:"user_id" gorm:"index;comment:所有者用户ID"`
	ProjectId  int     `json:"project_id" gorm:"index;default:0;comment:所属项目ID（可 0）"`
	TeamId     int     `json:"team_id" gorm:"index;default:0;comment:所属团队空间ID（0 个人空间，API.md 20）"`
	Type       string  `json:"type" gorm:"type:varchar(20);index;comment:类型：image/video/audio/text/other"`
	Name       string  `json:"name" gorm:"type:varchar(200);comment:文件名"`
	Url        string  `json:"url" gorm:"type:varchar(1000);comment:访问地址"`
	CoverUrl   string  `json:"cover_url" gorm:"type:varchar(1000);default:'';comment:封面（视频自动抽帧）"`
	StorageKey string  `json:"storage_key" gorm:"type:varchar(500);default:'';comment:存储路径"`
	Mime       string  `json:"mime" gorm:"type:varchar(100);default:'';comment:MIME"`
	Size       int64   `json:"size" gorm:"default:0;comment:字节数"`
	Width      int     `json:"width" gorm:"default:0;comment:宽（图片/视频）"`
	Height     int     `json:"height" gorm:"default:0;comment:高（图片/视频）"`
	Duration   float64 `json:"duration" gorm:"default:0;comment:时长秒（音视频）"`
	Source     string  `json:"source" gorm:"type:varchar(20);default:'upload';comment:来源：upload/generated"`
	TaskId     int     `json:"task_id" gorm:"default:0;comment:产物来源任务ID"`
	// ImportFrom 跨空间引入（API.md 36.1）时的源资产 id：同一资产在同一空间只复制一行
	ImportFrom int            `json:"import_from,omitempty" gorm:"default:0;index;comment:跨空间引入的源资产ID"`
	CreatedAt  int64          `json:"created_at" gorm:"bigint;comment:创建时间（Unix 秒）"`
	DeletedAt  gorm.DeletedAt `json:"deleted_at" gorm:"index;comment:删除时间"`
	Favorited  bool           `json:"favorited" gorm:"-"`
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

// 资产在团队中可共同浏览，改名、查看引用、移入回收站等操作只允许本人。
func ownedSpaceAssets(userId, teamId int) *gorm.DB {
	return DB.Model(&Asset{}).Where("user_id = ? AND team_id = ?", userId, teamId)
}

func RequireOwnedSpaceAsset(userId, teamId, id int) error {
	return wrapNotFound(ownedSpaceAssets(userId, teamId).Select("id").First(&Asset{}, id).Error)
}

func GetOwnedSpaceAssets(userId, teamId int, ids []int) (map[int]*Asset, error) {
	var rows []*Asset
	if err := ownedSpaceAssets(userId, teamId).Select("id, name").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[int]*Asset, len(rows))
	for _, row := range rows {
		out[row.Id] = row
	}
	return out, nil
}

func RenameAsset(userId, teamId, id int, name string) error {
	result := ownedSpaceAssets(userId, teamId).Where("id = ?", id).Update("name", name)
	if result.Error == nil && result.RowsAffected == 0 {
		// MySQL 写入相同名称不计作修改。
		return RequireOwnedSpaceAsset(userId, teamId, id)
	}
	return result.Error
}

// AssetFilter 资产列表过滤条件。
type AssetFilter struct {
	UserId     int
	ProjectId  int
	Unassigned bool
	Favorite   bool
	Sort       string
	Type       string
	Source     string
	Keyword    string
	// OmitMedia 用户资产列表默认不收加工文件（裁切 / 抽帧 / 蒙版，source=media）。显式传 source 时不忽略。
	OmitMedia bool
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

// GetAssets 资产列表。列表和收藏都必须先限定当前可见空间。
func GetAssets(filter AssetFilter, pageInfo *common.PageInfo) (list []*Asset, total int64, err error) {
	query := DB.Model(&Asset{})
	if filter.Space {
		query = inAssetLibrarySpace(query, filter.UserId, filter.TeamId)
	} else if filter.UserId > 0 {
		query = query.Where("user_id = ?", filter.UserId)
	}
	if filter.ProjectId > 0 || filter.Unassigned {
		query = query.Where("project_id = ?", filter.ProjectId)
	}
	if filter.Favorite {
		favs := DB.Model(&AssetFavorite{}).Select("asset_id").Where("user_id = ?", filter.UserId)
		query = query.Where("id IN (?)", favs)
	}
	if filter.Type != "" {
		query = query.Where("type = ?", filter.Type)
	}
	if sources := LibrarySources(filter.Source); sources != nil {
		query = query.Where("source IN ?", sources)
	} else if filter.Source != "" {
		query = query.Where("source = ?", filter.Source)
	} else if filter.OmitMedia {
		query = query.Where("source <> ?", AssetSourceMedia)
	}
	if filter.Keyword != "" {
		like := "%" + filter.Keyword + "%"
		projects := inAssetLibrarySpace(DB.Model(&Project{}), filter.UserId, filter.TeamId).
			Select("id").Where("name LIKE ?", like)
		// 团队成员共享产物，但不能通过关键词探查其他成员的任务提示词。
		tasks := DB.Model(&GenerationTask{}).Select("id").
			Where("user_id = ? AND team_id = ? AND prompt LIKE ?", filter.UserId, filter.TeamId, like)
		query = query.Where("(name LIKE ? OR project_id IN (?) OR task_id IN (?))", like, projects, tasks)
	}
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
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
	if err = query.Order(order).Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error; err != nil {
		return nil, 0, err
	}
	if filter.Favorite {
		for _, item := range list {
			item.Favorited = true
		}
	} else if filter.Space {
		err = AttachAssetFavorites(filter.UserId, list)
	}
	return list, total, err
}

// DeleteUserAsset 软删除资产。
func DeleteUserAsset(userId, teamId, id int) error {
	return deleteOne(ownedSpaceAssets(userId, teamId).Where("id = ?", id), &Asset{})
}

// DeleteUserAssets 把本人的多条资产一并软删除。空列表不碰表。
func DeleteUserAssets(userId, teamId int, ids []int) error {
	if userId <= 0 || len(ids) == 0 {
		return nil
	}
	return ownedSpaceAssets(userId, teamId).Where("id IN ?", ids).Delete(&Asset{}).Error
}

// ===== 管理端 =====

// GetAssetsAdmin 管理端列表；trashed: "" 全部 / "1" 正常 / "2" 回收站。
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

// AdminTrashAsset 管理端移入回收站。
func AdminTrashAsset(id int) error {
	result := DB.Where("id = ?", id).Delete(&Asset{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// AdminRestoreAsset 管理端恢复。
func AdminRestoreAsset(id int) error {
	result := DB.Unscoped().Model(&Asset{}).Where("id = ? AND deleted_at IS NOT NULL", id).Update("deleted_at", nil)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// AdminDeleteAsset 管理端物理删除（文件由 controller 清理）。
func AdminDeleteAsset(id int) error {
	result := DB.Unscoped().Where("id = ?", id).Delete(&Asset{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// GetUserTrashAssets 回收站仅含当前空间下本人的素材，不含加工文件。
func GetUserTrashAssets(userId, teamId int, source string, pageInfo *common.PageInfo) (list []*Asset, total int64, err error) {
	query := ownedSpaceAssets(userId, teamId).Unscoped().Where("deleted_at IS NOT NULL AND source <> ?", AssetSourceMedia)
	if sources := LibrarySources(source); sources != nil {
		query = query.Where("source IN ?", sources)
	} else if source != "" {
		query = query.Where("source = ?", source)
	}
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = query.Order("deleted_at desc, id desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	return list, total, err
}

// PurgeUserAsset 彻底删除回收站里的一条资产。不在回收站的不会删。
// 返回需要从存储删掉的 key；同一地址还有别的资产行用着时返回空串。
func PurgeUserAsset(userId, teamId, id int) (string, error) {
	var asset Asset
	trash := ownedSpaceAssets(userId, teamId).Unscoped().
		Where("id = ? AND deleted_at IS NOT NULL AND source <> ?", id, AssetSourceMedia).Session(&gorm.Session{})
	if err := trash.First(&asset).Error; err != nil {
		return "", wrapNotFound(err)
	}
	// 删除时再次限定回收站，避免把并发恢复的资产连同文件一起删掉。
	if err := deleteOne(trash, &Asset{}); err != nil {
		return "", err
	}
	if asset.StorageKey != "" && !assetUrlStillReferenced(asset.Url, asset.Id) {
		return asset.StorageKey, nil
	}
	return "", nil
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

// PurgeTrashedAssetsBefore 物理删除回收站中早于 cutoff 的资产，返回其 storage_key 供清理文件。
func PurgeTrashedAssetsBefore(cutoff int64) ([]string, error) {
	var list []*Asset
	if err := DB.Unscoped().Where("deleted_at IS NOT NULL AND UNIX_TIMESTAMP(deleted_at) < ?", cutoff).Find(&list).Error; err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(list))
	for _, a := range list {
		if err := DB.Unscoped().Delete(a).Error; err != nil {
			return keys, err
		}
		// 还有别的资产行指向同一地址——跨空间引入的副本（API.md 36.1），在回收站里的也算——文件要留着
		if a.StorageKey != "" && !assetUrlStillReferenced(a.Url, a.Id) {
			keys = append(keys, a.StorageKey)
		}
	}
	return keys, nil
}

// assetUrlStillReferenced 除 exceptId 外是否还有资产行用着这个地址。
// 回收站里的行也算：它还能被恢复，文件删了恢复回来就是裂图。
func assetUrlStillReferenced(url string, exceptId int) bool {
	if url == "" {
		return false
	}
	var n int64
	DB.Unscoped().Model(&Asset{}).Where("url = ? AND id <> ?", url, exceptId).Count(&n)
	return n > 0
}

// SumAssetSize 一组用户未删除资产的总字节数，云存储额度校验用。
func SumAssetSize(userIds []int) int64 {
	if len(userIds) == 0 {
		return 0
	}
	var n int64
	DB.Model(&Asset{}).Select("COALESCE(SUM(size), 0)").Where("user_id IN ?", userIds).Scan(&n)
	return n
}

// FindImportedAsset 当前空间里从 from 引入过的那一行（API.md 36.1）；没有返回 ErrNotFound。
func FindImportedAsset(userId, teamId, from int) (*Asset, error) {
	a := &Asset{}
	query := DB.Where("import_from = ? AND source = ?", from, AssetSourceImport)
	if teamId > 0 {
		query = query.Where("team_id = ?", teamId)
	} else {
		query = query.Where("user_id = ? AND team_id = 0", userId)
	}
	if err := query.Order("id asc").First(a).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return a, nil
}

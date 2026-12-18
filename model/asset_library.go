package model

import (
	"errors"

	"easytv-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	AssetLibrary          = "library"
	AssetPurposeProject   = "project"
	AssetPurposeAuxiliary = "auxiliary"
)

var ErrLibraryChanged = errors.New("资产分类已更新，请刷新后重试")

func (a Asset) IsAuxiliary() bool { return a.Purpose == AssetPurposeAuxiliary }
func (a Asset) IsProjectMedia() bool {
	return !a.IsAuxiliary() && (a.Source == AssetSourceMedia || a.Purpose == AssetPurposeProject)
}

// 普通上传、生成和成片始终计量。只有未收录的加工文件和辅助附件不占套餐额度。
func (a Asset) InternalStorage() bool {
	return a.IsAuxiliary() || (a.IsProjectMedia() && a.LibraryCategory == "")
}

const internalAssetSQL = "(COALESCE(purpose,'') = 'auxiliary' OR ((COALESCE(source,'') = 'media' OR COALESCE(purpose,'') = 'project') AND COALESCE(library_category,'') = ''))"

func BillableAssets(db *gorm.DB) *gorm.DB {
	return db.Where("NOT " + internalAssetSQL)
}

func InternalAssets(db *gorm.DB) *gorm.DB {
	return db.Where(internalAssetSQL)
}

func ValidLibraryCategory(category string) bool {
	switch category {
	case "character", "scene", "prop", "style", "video", "audio", "other":
		return true
	}
	return false
}

// IsLibrary 默认只列主动收录的素材。收藏未指定来源时可跨来源查看。
func (filter AssetFilter) IsLibrary() bool {
	return filter.Source == AssetLibrary || (filter.Source == "" && !filter.Favorite)
}

// 收藏和回收站共用同一可见性条件，兼容未写用途的旧记录。
func visibleAssets(db *gorm.DB) *gorm.DB {
	return db.Where("((source <> ? AND COALESCE(purpose,'') <> 'project') OR library_category <> '') AND COALESCE(purpose,'') <> 'auxiliary'", AssetSourceMedia)
}

// SetLibraryCategoryTx 只改变当前空间中本人已有的记录，不创建文件或副本。
// 空分类代表取消收录。旧页面不能覆盖别处已经更改的分类。
func SetLibraryCategoryTx(tx *gorm.DB, userID, teamID, id int, previous, category string, check func(int64) error) error {
	if userID <= 0 || teamID < 0 || id <= 0 || (category != "" && !ValidLibraryCategory(category)) {
		return ErrNotFound
	}
	if teamID > 0 {
		var member TeamMember
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("team_id=? AND user_id=?", teamID, userID).Take(&member).Error
		if err != nil {
			return wrapNotFound(err)
		}
		if member.EffectivePermission() == TeamPermViewer {
			return ErrNotFound
		}
	}
	var a Asset
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND user_id=? AND team_id=?", id, userID, teamID).Take(&a).Error
	if err != nil {
		return wrapNotFound(err)
	}
	if a.IsAuxiliary() || a.Url == "" || !IsValidAssetType(a.Type) {
		return ErrNotFound
	}
	if a.LibraryCategory == category {
		return nil
	}
	if a.LibraryCategory != previous {
		return ErrLibraryChanged
	}
	if a.IsTemporaryMedia() && category != "" {
		if check == nil {
			return ErrAssetCheckIncomplete
		}
		if err := check(a.Size); err != nil {
			return err
		}
	}
	fields := map[string]any{"library_category": category}
	if a.RecycleAfter > 0 && category == "" {
		fields["recycle_after"] = common.GetTimestamp() + MediaRetentionSeconds
	}
	return tx.Model(&a).Updates(fields).Error
}

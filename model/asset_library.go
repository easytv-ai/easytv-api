package model

import (
	"errors"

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

func ValidLibraryCategory(category string) bool {
	switch category {
	case "character", "scene", "prop", "style", "video", "audio", "other":
		return true
	}
	return false
}

// 全部记录、收藏和回收站共用同一可见性条件，兼容未写用途的旧记录。
func visibleAssets(db *gorm.DB) *gorm.DB {
	return db.Where("((source <> ? AND COALESCE(purpose,'') <> 'project') OR library_category <> '') AND COALESCE(purpose,'') <> 'auxiliary'", AssetSourceMedia)
}

// SetLibraryCategory 只改变当前空间中本人已有的记录，不创建文件或副本。
// 空分类代表取消收录。旧页面不能覆盖别处已经更改的分类。
func SetLibraryCategory(userID, teamID, id int, previous, category string) error {
	if userID <= 0 || teamID < 0 || id <= 0 || (category != "" && !ValidLibraryCategory(category)) {
		return ErrNotFound
	}
	return DB.Transaction(func(tx *gorm.DB) error {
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
		return tx.Model(&a).Update("library_category", category).Error
	})
}

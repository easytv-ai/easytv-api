package model

import (
	"easytv-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AssetFavorite 软删除时保留收藏，彻底清理原资产时级联删除所有人的收藏记录。
type AssetFavorite struct {
	UserId    int    `gorm:"primaryKey;autoIncrement:false"`
	AssetId   int    `gorm:"primaryKey;autoIncrement:false;index"`
	Asset     *Asset `gorm:"foreignKey:AssetId;constraint:OnDelete:CASCADE"`
	CreatedAt int64  `gorm:"bigint"`
}

func (AssetFavorite) TableName() string { return "asset_favorite" }

func ToggleAssetFavorite(userId, teamId, assetId int) (bool, error) {
	var favorited bool
	err := DB.Transaction(func(tx *gorm.DB) error {
		// 串行处理同一素材的切换，避免并发点击创建重复收藏。
		query := inAssetLibrarySpace(tx, userId, teamId).Select("id").
			Where("id = ? AND source <> ?", assetId, AssetSourceMedia).Clauses(clause.Locking{Strength: "UPDATE"})
		if err := query.First(&Asset{}).Error; err != nil {
			return wrapNotFound(err)
		}
		removed := tx.Where("user_id = ? AND asset_id = ?", userId, assetId).Delete(&AssetFavorite{})
		if removed.Error != nil || removed.RowsAffected != 0 {
			return removed.Error
		}
		favorited = true
		return tx.Create(&AssetFavorite{UserId: userId, AssetId: assetId, CreatedAt: common.GetTimestamp()}).Error
	})
	return favorited, err
}

// AttachAssetFavorites 一次读取当前用户在本页的收藏。
func AttachAssetFavorites(userId int, list []*Asset) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]int, 0, len(list))
	for _, a := range list {
		ids = append(ids, a.Id)
	}
	var found []int
	if err := DB.Model(&AssetFavorite{}).Where("user_id = ? AND asset_id IN ?", userId, ids).Pluck("asset_id", &found).Error; err != nil {
		return err
	}
	set := make(map[int]bool, len(found))
	for _, id := range found {
		set[id] = true
	}
	for _, a := range list {
		a.Favorited = set[a.Id]
	}
	return nil
}

package model

import (
	"easytv-api/common"

	"gorm.io/gorm"
)

// StyleFavorite 风格收藏（用户 × 风格唯一）。
type StyleFavorite struct {
	Id        int   `json:"id" gorm:"comment:风格收藏ID"`
	UserId    int   `json:"user_id" gorm:"uniqueIndex:idx_style_fav,priority:1;index;comment:用户ID"`
	StyleId   int   `json:"style_id" gorm:"uniqueIndex:idx_style_fav,priority:2;index;comment:风格ID"`
	CreatedAt int64 `json:"created_at" gorm:"bigint;comment:收藏时间"`
}

func (StyleFavorite) TableName() string { return "style_favorite" }

// ToggleStyleFavorite 收藏或取消。公开风格和本人的风格可以收藏。
func ToggleStyleFavorite(userId, styleId int) (bool, error) {
	if userId <= 0 || styleId <= 0 {
		return false, ErrNotFound
	}
	favorited := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		var style Style
		if err := tx.Where("id = ?", styleId).First(&style).Error; err != nil {
			return wrapNotFound(err)
		}
		if !CanUseStyle(&style, userId) {
			return ErrNotFound
		}
		res := tx.Where("user_id = ? AND style_id = ?", userId, styleId).Delete(&StyleFavorite{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected > 0 {
			return nil
		}
		favorited = true
		return tx.Create(&StyleFavorite{UserId: userId, StyleId: styleId, CreatedAt: common.GetTimestamp()}).Error
	})
	return favorited, err
}

// StyleFavoriteSet 这批风格里当前用户已收藏的 id。
func StyleFavoriteSet(userId int, ids []int) map[int]bool {
	out := map[int]bool{}
	if userId <= 0 || len(ids) == 0 {
		return out
	}
	var found []int
	DB.Model(&StyleFavorite{}).Where("user_id = ? AND style_id IN ?", userId, ids).Pluck("style_id", &found)
	for _, id := range found {
		out[id] = true
	}
	return out
}

// ListFavoriteStyles 我的收藏，按收藏时间倒序。只返回仍可见的行。
func ListFavoriteStyles(userId int, kind string, limit int) ([]*Style, error) {
	if userId <= 0 {
		return []*Style{}, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	var rows []StyleFavorite
	if err := DB.Where("user_id = ?", userId).Order("id desc").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return []*Style{}, nil
	}
	ids := make([]int, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.StyleId)
	}
	var found []*Style
	query := DB.Where("id IN ?", ids).
		Where("(user_id = ?) OR "+publicStyleClause, userId, StyleStatusOn, StyleStatusAccepted)
	if err := applyStyleKindFilter(query, kind).Find(&found).Error; err != nil {
		return nil, err
	}
	byID := map[int]*Style{}
	for _, item := range found {
		byID[item.Id] = item
	}
	out := make([]*Style, 0, len(found))
	for _, id := range ids {
		if item := byID[id]; item != nil {
			out = append(out, item)
		}
	}
	return out, nil
}

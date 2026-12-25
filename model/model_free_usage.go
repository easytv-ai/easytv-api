package model

import (
	"errors"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 免费额度不依赖网关的定价单位。个人与团队空间共用实际操作人的额度。
func (p *ModelPrice) FreeQuotaUnit() string {
	switch p.Type {
	case TaskTypeText:
		return "call"
	case TaskTypeAudio:
		if strings.Contains(strings.ToLower(p.Model), "realtime") {
			return ""
		}
		if p.HasAbility(AbilityTranscribe) {
			return "second"
		}
		if p.CanSynthesize() {
			return "character"
		}
	}
	return ""
}

func (p *ModelPrice) HasFreeQuota() bool {
	return p.FreeEnabled && p.DailyFreeQuota > 0 && p.FreeQuotaUnit() != ""
}

type ModelFreeUsage struct {
	Id      int
	UserId  int    `gorm:"not null;uniqueIndex:idx_model_free_day"`
	Day     string `gorm:"type:char(10);not null;uniqueIndex:idx_model_free_day"`
	PriceId int    `gorm:"not null;uniqueIndex:idx_model_free_day"`
	Unit    string `gorm:"type:varchar(12);not null;uniqueIndex:idx_model_free_day"`
	Used    int    `gorm:"not null;default:0"`
}

func (ModelFreeUsage) TableName() string { return "model_free_usage" }

func ModelFreeRemaining(userId int, day string, prices []*ModelPrice) (map[int]int, error) {
	left := map[int]int{}
	units := map[int]string{}
	for _, p := range prices {
		if p.HasFreeQuota() {
			left[p.Id] = p.DailyFreeQuota
			units[p.Id] = p.FreeQuotaUnit()
		}
	}
	if userId <= 0 || len(left) == 0 {
		return left, nil
	}
	var rows []ModelFreeUsage
	if err := DB.Where("user_id = ? AND day = ?", userId, day).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		if units[row.PriceId] == row.Unit {
			left[row.PriceId] = max(0, left[row.PriceId]-row.Used)
		}
	}
	return left, nil
}

// 调用方提供事务。唯一键处理当日第一笔并发，条件自增保证不会超发。
// 返回零表示整单放不下，原额度保留，不能先扣一部分再收全价。
func ReserveModelFree(tx *gorm.DB, p *ModelPrice, userId int, day string, units int) (int, error) {
	if !p.HasFreeQuota() || units <= 0 || userId <= 0 || p.Id <= 0 || day == "" {
		return 0, errors.New("免费额度参数无效")
	}
	if units > p.DailyFreeQuota {
		return 0, nil
	}
	key := ModelFreeUsage{UserId: userId, Day: day, PriceId: p.Id, Unit: p.FreeQuotaUnit()}
	row := key
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return 0, err
	}
	result := tx.Model(&ModelFreeUsage{}).Where(&key).Where("used <= ?", p.DailyFreeQuota-units).UpdateColumn("used", gorm.Expr("used + ?", units))
	if result.Error != nil || result.RowsAffected == 0 {
		return 0, result.Error
	}
	var id int
	if err := tx.Model(&ModelFreeUsage{}).Where(&key).Select("id").Take(&id).Error; err != nil {
		return 0, err
	}
	return id, nil
}

func ReturnModelFree(tx *gorm.DB, id, units int) error {
	if id <= 0 || units <= 0 {
		return nil
	}
	return updateOne(tx.Model(&ModelFreeUsage{}).Where("id = ? AND used >= ?", id, units), map[string]any{"used": gorm.Expr("used - ?", units)})
}

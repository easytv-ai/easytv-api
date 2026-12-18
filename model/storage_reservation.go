package model

import "gorm.io/gorm"

// StorageReservation 仅表示一次上传对现有云存储额度的临时占用。
// 成功时与资产同步转为 committed，失败只改状态。过期的 held 自动退出统计。
// 保留请求摘要用于幂等，不记录原始客户端键或本地路径。
type StorageReservation struct {
	RequestHash string `gorm:"type:char(64);primaryKey"`
	PayloadHash string `gorm:"type:char(64)"`
	Attempt     string `gorm:"type:char(64)"`
	UserId      int    `gorm:"index:idx_storage_lease"`
	TeamId      int
	ProjectId   int `gorm:"default:0"`
	Bytes       int64
	Internal    bool   `gorm:"default:false"`
	State       string `gorm:"type:varchar(16);index:idx_storage_lease"`
	ExpiresAt   int64  `gorm:"index:idx_storage_lease"`
	AssetId     int
	CreatedAt   int64
	UpdatedAt   int64
}

func (StorageReservation) TableName() string { return "storage_reservation" }

const (
	ReservationHeld      = "held"
	ReservationCommitted = "committed"
	ReservationReleased  = "released"
)

// ReservedStorageBytes 与 SumAssetSize 使用同一组用户。导入沿用 size=0 的
// 独立副本策略，不会重复占用文件的容量。
func ReservedStorageBytes(tx *gorm.DB, userIds []int, now int64) (int64, error) {
	var held int64
	err := tx.Model(&StorageReservation{}).Select("COALESCE(SUM(bytes), 0)").
		Where("COALESCE(internal,0) = 0 AND user_id IN ? AND state = ? AND expires_at > ?", userIds, ReservationHeld, now).Scan(&held).Error
	return held, err
}

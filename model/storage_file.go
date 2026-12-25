package model

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"gorm.io/gorm"
)

// StorageFile records the actual destination before transfer. A URL is a
// lookup hint only. An interrupted/failed transfer is never a deletion order.
type StorageFile struct {
	Id             int
	ObjectIdentity string `gorm:"type:char(64);uniqueIndex"`
	Provider       string `gorm:"size:16"`
	Instance       string `gorm:"size:512"`
	Bucket         string `gorm:"size:255"`
	StorageKey     string `gorm:"size:1024"`
	URLHash        string `gorm:"type:char(64);index"`
	Checksum       string `gorm:"type:char(64)"`
	Size           int64
	State          string `gorm:"size:24;index"`
	// 视频登记后由同环境的后台任务按 ETag 条件读取，独立回填 SHA-256。
	VideoETag     string `json:"-" gorm:"column:video_etag;size:128;default:null"`
	VideoCheckAt  int64  `json:"-" gorm:"index;default:null"`
	VideoCheckTag string `json:"-" gorm:"size:32;default:null"`
	// 自动补登时记录源站对象代次的摘要，物理清理时再次比对。
	HistoricalStamp string `json:"-" gorm:"type:char(64);default:null"`
	PurgeMediaId    int    `json:"-" gorm:"default:null"`
	// 只保留定位清理记录所需的编号和受控原因码。文件行在清理成功后仍然存在。
	PurgeAssetId   int    `json:"-" gorm:"default:null"`
	PurgeUserId    int    `json:"-" gorm:"default:null"`
	PurgeTeamId    int    `json:"-" gorm:"default:null"`
	PurgeSlot      string `json:"-" gorm:"size:16;default:null"`
	PurgeReason    string `json:"-" gorm:"size:32;default:null"`
	StorageRetryAt int64  `json:"-" gorm:"index;default:null"`
	CreatedAt      int64
	UpdatedAt      int64
}

func (StorageFile) TableName() string { return "storage_file" }

const (
	FileUploading  = "uploading"
	FileReady      = "ready"
	FileUnverified = "unverified"
)

// FileId can be zero for legacy media. The unresolved binding still protects
// its source asset; recording it must not guess a bucket from today's config.
type StorageFileRef struct {
	Id            int
	OwnerType     string `gorm:"size:40;uniqueIndex:uk_storage_ref"`
	OwnerId       int    `gorm:"uniqueIndex:uk_storage_ref"`
	Slot          string `gorm:"size:96;uniqueIndex:uk_storage_ref"`
	AssetId       int    `gorm:"index"`
	FileId        int    `gorm:"index"`
	URLHash       string `gorm:"type:char(64);index"`
	RequiresAsset bool
	Active        bool
	UpdatedAt     int64
	// 仅在投影时锁定带查询参数或片段的原地址，不落库、不用于文件归属。
	baseURLHash string
}

func (StorageFileRef) TableName() string { return "storage_file_ref" }

// Explicit scope of an independent import. An import never confers rights
// on the original asset. No access is granted by a file reference alone.
type AssetGrant struct {
	Id          int
	AssetId     int `gorm:"uniqueIndex"`
	FromAssetId int `gorm:"index"`
	UserId      int
	TeamId      int
	Purpose     string `gorm:"size:24"`
	Active      bool
	UpdatedAt   int64
}

func (AssetGrant) TableName() string { return "asset_grant" }

// Re-read the owner when replaying this transactional change log. Do not
// use event IDs as row revisions, or assume that transactions commit in order.
type StorageChange struct {
	Id        int64
	OwnerType string `gorm:"size:40;index:idx_storage_change_owner"`
	OwnerId   int    `gorm:"index:idx_storage_change_owner"`
	// Nil means that the business row does not itself define this value.
	// In particular, an unknown team must never be inferred as personal.
	OwnerVersion *int64
	TeamId       *int
	Action       string `gorm:"size:16"`
	CreatedAt    int64
}

func (StorageChange) TableName() string { return "storage_change" }

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func NewStorageFile(provider, instance, bucket, key string) StorageFile {
	return StorageFile{Provider: provider, Instance: instance, Bucket: bucket, StorageKey: key,
		ObjectIdentity: digest(strings.Join([]string{provider, instance, bucket, key}, "\x00")), State: FileUploading}
}

func BeginStorageFile(db *gorm.DB, provider, instance, bucket, key string) (*StorageFile, error) {
	f := NewStorageFile(provider, instance, bucket, key)
	return &f, db.Create(&f).Error
}

func FinishStorageFile(db *gorm.DB, id int, url, hash string, size int64, verified bool) error {
	state := FileUnverified
	if verified && url != "" {
		state = FileReady
	}
	fields := map[string]any{"size": size, "checksum": hash, "state": state}
	if url != "" {
		fields["url_hash"] = digest(url)
	}
	res := db.Model(&StorageFile{}).Where("id = ? AND state = ?", id, FileUploading).Updates(fields)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return errors.New("文件登记状态已变化")
	}
	return nil
}

// Called after the source asset is locked, before allowing a soft delete.
// Legacy records and older writers still need a separate conservative check.
func blockedAssetIdsTx(tx *gorm.DB, ids []int) ([]int, error) {
	if len(ids) == 0 || !StorageTrackingEnabled(tx) {
		return nil, nil
	}
	var blocked []int
	// 删除事务在建立读快照前已按顺序锁定全部候选资产；写入者新增
	// 依赖时也要获取该锁。引用行不必再加锁，预览可使用同一只读查询。
	err := tx.Model(&StorageFileRef{}).Distinct("asset_id").
		Where("asset_id IN ? AND (active = ? OR "+strings.ReplaceAll(draftRefActive, "r.", "")+") AND requires_asset = ?", ids, true, true).
		Order("asset_id").Pluck("asset_id", &blocked).Error
	return blocked, err
}

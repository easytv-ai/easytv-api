package model

// AssetMultipartUpload 仅持久化续传所需的元信息。分片状态由 OSS 维护，
// 配额、有效期和最终资产由 StorageReservation 统一管理。
type AssetMultipartUpload struct {
	Id              string `gorm:"primaryKey;type:char(32)"`
	RequestHash     string `gorm:"uniqueIndex;type:char(64)"`
	UserId          int
	RequestTeamId   int
	TeamId          int
	ProjectId       int
	CanvasId        int
	Name            string `gorm:"type:varchar(200)"`
	Mime            string `gorm:"type:varchar(32)"`
	Source          string `gorm:"type:varchar(32)"`
	LibraryCategory string `gorm:"type:varchar(64)"`
	Bytes           int64
	StorageKey      string `gorm:"type:varchar(255)"`
	DestinationHash string `gorm:"type:char(64)"`
	FileId          int
	UploadId        string `gorm:"type:varchar(512)"`
	LeaseUntil      int64
	CreatedAt       int64
}

func (AssetMultipartUpload) TableName() string { return "asset_multipart_upload" }

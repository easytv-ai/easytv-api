package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const uploadReservationTTL = 30 * time.Minute

var errStorageCheck = errors.New("核验上传请求失败，请稍后重试")
var errUploadExpired = errors.New("上传预占已失效，请重新上传")

// UploadReservation 上传文件期间不持有数据库锁。失败释放只针对本次尝试，
// 不能释放同一个请求键过期后重新取得的额度。
type UploadReservation struct {
	row *model.StorageReservation
}

func uploadDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// 可选 Idempotency-Key 按用户、空间隔离。仅使用该键时预读内容摘要，
// 避免同名同大小的不同文件被误判为重试。未提供键仍可主动重复上传。
func uploadReservationRow(asset *model.Asset, key string, source io.ReadSeeker) (*model.StorageReservation, error) {
	key = strings.TrimSpace(key)
	if len(key) > 256 {
		return nil, errors.New("上传请求标识过长")
	}
	row := &model.StorageReservation{UserId: asset.UserId, TeamId: asset.TeamId, ProjectId: asset.ProjectId, Bytes: asset.Size, Internal: asset.InternalStorage(), State: model.ReservationHeld, Attempt: uploadDigest(asset.StorageKey)}
	row.RequestHash = uploadDigest("attempt:" + asset.StorageKey)
	if key != "" {
		n := asset.Size
		sum := "direct"
		if source != nil {
			hash := sha256.New()
			copied, err := io.Copy(hash, source)
			if err != nil || copied != asset.Size {
				return nil, errors.New("文件内容不完整，请重新上传")
			}
			if _, err := source.Seek(0, io.SeekStart); err != nil {
				return nil, errors.New("读取文件失败")
			}
			n, sum = copied, fmt.Sprintf("%x", hash.Sum(nil))
		}
		row.RequestHash = uploadDigest(fmt.Sprintf("client:%d:%d:%s", asset.UserId, asset.TeamId, key))
		if asset.ProjectId > 0 {
			// 以项目定位原请求。如果项目已换空间，用同一个键重试会被下方的空间比对拒绝。
			row.RequestHash = uploadDigest(fmt.Sprintf("project:%d:%d:%s", asset.UserId, asset.ProjectId, key))
		}
		row.PayloadHash = uploadDigest(fmt.Sprintf("%d:%d:%q:%q:%q:%s", asset.ProjectId, n, asset.Name, asset.Mime, asset.Source, sum))
		if asset.LibraryCategory != "" {
			row.PayloadHash = uploadDigest(row.PayloadHash + ":library:" + asset.LibraryCategory)
		}
		if asset.Purpose != "" {
			row.PayloadHash = uploadDigest(row.PayloadHash + ":" + asset.Purpose)
		}
	}
	return row, nil
}

// ReserveDirectUpload 直传不读文件内容：按声明的大小、名字和用途预占。
func ReserveDirectUpload(asset *model.Asset, key string) (*UploadReservation, *model.Asset, error) {
	return reserveUpload(asset, key, nil)
}

func resumeDirectReservation(t *directTicket) (*UploadReservation, *model.Asset, error) {
	if t == nil {
		return nil, nil, errDirectExpired
	}
	if !model.StorageTrackingEnabled(model.DB) {
		return &UploadReservation{}, nil, nil
	}
	if t.ReqHash == "" {
		return nil, nil, errDirectExpired
	}
	var row model.StorageReservation
	if err := model.DB.Where("request_hash = ?", t.ReqHash).Take(&row).Error; err != nil {
		return nil, nil, errDirectExpired
	}
	if row.UserId != t.UserId || row.TeamId != t.TeamId || row.ProjectId != t.ProjectId || row.Bytes != t.Size {
		return nil, nil, errDirectExpired
	}
	if row.State == model.ReservationCommitted {
		var asset model.Asset
		if err := model.DB.Where("id = ? AND user_id = ? AND team_id = ?", row.AssetId, t.UserId, t.TeamId).Take(&asset).Error; err != nil {
			return nil, nil, errors.New("本次上传已完成，原素材当前不可用")
		}
		return nil, &asset, nil
	}
	if row.State != model.ReservationHeld || row.ExpiresAt <= common.GetTimestamp() {
		return nil, nil, errDirectExpired
	}
	return &UploadReservation{row: &row}, nil, nil
}

// ReleaseDirectReservation 直传失败或取消时释放仍处于 held 的预占。
func ReleaseDirectReservation(requestHash, storageKey string) {
	if requestHash == "" || storageKey == "" || !model.StorageTrackingEnabled(model.DB) {
		return
	}
	_ = model.DB.Model(&model.StorageReservation{}).
		Where("request_hash = ? AND attempt = ? AND state = ?", requestHash, uploadDigest(storageKey), model.ReservationHeld).
		Update("state", model.ReservationReleased).Error
}

func reserveUpload(asset *model.Asset, key string, source io.ReadSeeker) (*UploadReservation, *model.Asset, error) {
	if asset.UserId <= 0 || asset.TeamId < 0 || asset.ProjectId < 0 || asset.Size <= 0 || asset.StorageKey == "" {
		return nil, nil, errStorageCheck
	}
	if !model.StorageTrackingEnabled(model.DB) {
		return &UploadReservation{}, nil, nil
	}
	row, err := uploadReservationRow(asset, key, source)
	if err != nil {
		return nil, nil, err
	}

	var existing *model.Asset
	err = model.DB.Transaction(func(tx *gorm.DB) error {
		var e error
		existing, e = reserveUploadTx(tx, row)
		return e
	})
	if err != nil {
		return nil, nil, err
	}
	if existing != nil {
		return nil, existing, nil
	}
	return &UploadReservation{row: row}, nil, nil
}

// ReserveUpload 在文件传输前预占，重复请求命中已提交的资产时直接返回该记录。
func ReserveUpload(asset *model.Asset, key string, source io.ReadSeeker) (*UploadReservation, *model.Asset, error) {
	return reserveUpload(asset, key, source)
}

// CanUploadToProject 与项目编辑接口共用作者、管理员和编辑者权限。
// 作者若已离开团队，不再凭历史作者身份向该团队写入。
func CanUploadToProject(userId, projectId int) (*model.Project, bool) {
	if userId <= 0 || projectId <= 0 {
		return nil, false
	}
	p, err := model.GetProjectById(projectId)
	if err != nil {
		return nil, false
	}
	var member *model.TeamMember
	if p.TeamId > 0 {
		member = MembershipOf(userId)
	}
	return p, uploadProjectWritable(userId, p, member)
}

func uploadProjectWritable(userId int, p *model.Project, member *model.TeamMember) bool {
	if p.TeamId > 0 && (member == nil || member.TeamId != p.TeamId) {
		return false
	}
	FillProjectAccess(userId, member, p)
	return p.CanEdit
}

// 与项目换空间使用一样的锁序。预占、重试返回原记录、实际入库前均重新检查，
// 不允许上传过程中发生的权限撤销、项目移动或回收沿用原授权。
func lockUploadTarget(tx *gorm.DB, row *model.StorageReservation) error {
	var member *model.TeamMember
	if row.TeamId > 0 {
		var err error
		if member, err = model.LockTeamMembership(tx, row.TeamId, row.UserId); err != nil {
			return model.ErrNotTeamMember
		}
	}
	if row.ProjectId > 0 {
		var p model.Project
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "team_id", "user_id").
			Where("id = ? AND team_id = ?", row.ProjectId, row.TeamId).Take(&p).Error
		if err != nil || p.TeamId != row.TeamId || !uploadProjectWritable(row.UserId, &p, member) {
			return model.ErrNotFound
		}
	}
	return nil
}

// 仅串行化同一上传者的请求，跨空间共享短时防滥用窗口。
func lockUploadScope(tx *gorm.DB, row *model.StorageReservation, ids []int) error {
	if err := lockUploadTarget(tx, row); err != nil {
		return err
	}
	var locked []int
	if err := tx.Model(&model.User{}).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id IN ?", ids).Order("id").Pluck("id", &locked).Error; err != nil {
		return errStorageCheck
	}
	for _, id := range locked {
		if id == row.UserId {
			return nil
		}
	}
	return errStorageCheck
}

func reserveUploadTx(tx *gorm.DB, row *model.StorageReservation) (*model.Asset, error) {
	if err := lockUploadScope(tx, row, []int{row.UserId}); err != nil {
		return nil, err
	}
	now := common.GetTimestamp()
	var previous model.StorageReservation
	// 同一请求的预占和结转已由上方用户行串行化。对不存在的随机键加
	// FOR UPDATE 会在 InnoDB RR 下令不同用户的插入互相等待间隙锁。
	err := tx.Where("request_hash = ?", row.RequestHash).Take(&previous).Error
	create := errors.Is(err, gorm.ErrRecordNotFound)
	if err != nil && !create {
		return nil, errStorageCheck
	}
	if !create {
		if previous.UserId != row.UserId || previous.TeamId != row.TeamId || previous.ProjectId != row.ProjectId || previous.Bytes != row.Bytes || previous.PayloadHash != row.PayloadHash {
			return nil, errors.New("上传请求标识已用于其他文件")
		}
		switch previous.State {
		case model.ReservationCommitted:
			var asset model.Asset
			if err := tx.Where("id = ? AND user_id = ? AND team_id = ?", previous.AssetId, row.UserId, row.TeamId).Take(&asset).Error; err != nil || asset.ProjectId != row.ProjectId || asset.SourceRemoveReason == "expired" {
				return nil, errors.New("本次上传已完成，原素材当前不可用")
			}
			return &asset, nil
		case model.ReservationHeld:
			if previous.ExpiresAt > now {
				return nil, errors.New("该文件正在上传，请勿重复提交")
			}
		case model.ReservationReleased:
		default:
			return nil, errStorageCheck
		}
	}
	if err := checkUploadBurst(tx, row.UserId, row.Bytes, now); err != nil {
		return nil, err
	}
	row.ExpiresAt = now + int64(uploadReservationTTL/time.Second)
	if create {
		if err := tx.Create(row).Error; err != nil {
			return nil, errStorageCheck
		}
	} else {
		r := tx.Model(&previous).Updates(map[string]any{"state": model.ReservationHeld, "attempt": row.Attempt, "expires_at": row.ExpiresAt, "internal": row.Internal})
		if r.Error != nil || r.RowsAffected != 1 {
			return nil, errStorageCheck
		}
	}
	return nil, nil
}

// 限制短时上传流量，释放预占或切换用途不会绕过窗口。已保存的历史文件不计入。
func checkUploadBurst(tx *gorm.DB, userID int, size, now int64) error {
	limit := int64(common.GetEnvOrDefault("UPLOAD_BURST_MB", 2048)) << 20
	var recent int64
	if err := tx.Model(&model.StorageReservation{}).Where("user_id = ? AND updated_at > ?", userID, now-300).Select("COALESCE(SUM(bytes),0)").Scan(&recent).Error; err != nil || recent < 0 {
		return errStorageCheck
	}
	if size <= 0 || size > limit-recent {
		return errors.New("短时间内上传量过大，请稍后重试")
	}
	return nil
}

func SetLibraryCategory(userID, teamID, id int, previous, category string) error {
	return model.DB.Transaction(func(tx *gorm.DB) error {
		return model.SetLibraryCategoryTx(tx, userID, teamID, id, previous, category, func(size int64) error {
			if size <= 0 {
				return errStorageCheck
			}
			return nil
		})
	})
}

// RestoreLibraryAsset 与上传统一锁序，取得锁后再次校验所有权、状态及本次恢复的大小。
func RestoreLibraryAsset(userID, teamID, id int, admin bool) error {
	return restoreAsset(userID, teamID, id, admin, false)
}

func restoreTemporaryMedia(a *model.Asset) error {
	if !a.IsTemporaryMedia() {
		return model.ErrNotFound
	}
	return restoreAsset(a.UserId, a.TeamId, a.Id, false, true)
}

func restoreAsset(userID, teamID, id int, admin, temporaryOnly bool) error {
	var a model.Asset
	q := model.DB.Unscoped().Select("id,user_id,team_id").Where("id=? AND deleted_at IS NOT NULL", id)
	if !admin {
		if userID <= 0 {
			return model.ErrNotFound
		}
		q = q.Where("user_id=? AND team_id=?", userID, teamID)
	}
	if err := q.Take(&a).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return model.ErrNotFound
		}
		return err
	}

	return model.DB.Transaction(func(tx *gorm.DB) error {
		scope := model.StorageReservation{UserId: a.UserId, TeamId: a.TeamId}
		if err := lockUploadScope(tx, &scope, []int{a.UserId}); err != nil {
			return err
		}
		var locked model.Asset
		err := tx.Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id=? AND user_id=? AND team_id=? AND deleted_at IS NOT NULL", id, a.UserId, a.TeamId).Take(&locked).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return model.ErrNotFound
		}
		if err != nil {
			return err
		}
		// 画布撤销和任务重试只恢复临时加工文件。用户主动移除的库内素材
		// 必须由显式恢复入口处理，不能信任预查询时的用途和分类。
		if temporaryOnly && !locked.IsTemporaryMedia() {
			return model.ErrNotFound
		}
		updates := map[string]any{"deleted_at": nil, "media_purge_proof": nil, "media_reviewed_at": nil, "storage_check": nil, "storage_checked_at": nil, "storage_retry_at": nil}
		if locked.RecycleAfter > 0 || locked.MediaReviewedAt > 0 || locked.IsAuxiliary() {
			updates["recycle_after"] = common.GetTimestamp() + int64(model.CurrentRetentionPolicy().MediaDays)*86400
		}
		return tx.Unscoped().Model(&locked).Updates(updates).Error
	})
}

// Commit 资产、文件关联和占用结转必须一起提交。过期后即使文件已传完，
// 也不能用失效的预占写入资产；调用方仍会按原流程将文件标为待核对。
func (r *UploadReservation) Commit(asset *model.Asset) error {
	return r.commitUpload(asset, nil)
}

func (r *UploadReservation) commitUpload(asset *model.Asset, finish func(*gorm.DB) error) error {
	row := r.row
	if row == nil {
		return model.DB.Transaction(func(tx *gorm.DB) error {
			if err := lockUploadTarget(tx, &model.StorageReservation{UserId: asset.UserId, TeamId: asset.TeamId, ProjectId: asset.ProjectId}); err != nil {
				return err
			}
			return asset.InsertTx(tx)
		})
	}
	if asset.UserId != row.UserId || asset.TeamId != row.TeamId || asset.ProjectId != row.ProjectId || asset.Size != row.Bytes || asset.InternalStorage() != row.Internal || uploadDigest(asset.StorageKey) != row.Attempt {
		return errUploadExpired
	}
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		if err := lockUploadScope(tx, row, []int{row.UserId}); err != nil {
			return err
		}
		if row.ExpiresAt <= common.GetTimestamp() {
			return errUploadExpired
		}
		if finish != nil {
			if err := finish(tx); err != nil {
				return err
			}
		}
		if err := asset.InsertTx(tx); err != nil {
			return err
		}
		res := r.pending(tx).Where("expires_at > ?", common.GetTimestamp()).
			Updates(map[string]any{"state": model.ReservationCommitted, "asset_id": asset.Id})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errUploadExpired
		}
		return nil
	})
	if err == nil {
		row.State = model.ReservationCommitted
	}
	return err
}

func (r *UploadReservation) pending(tx *gorm.DB) *gorm.DB {
	return tx.Model(&model.StorageReservation{}).Where("request_hash = ? AND attempt = ? AND state = ?", r.row.RequestHash, r.row.Attempt, model.ReservationHeld)
}

func (r *UploadReservation) Release() {
	if r == nil || r.row == nil || r.row.State == model.ReservationCommitted {
		return
	}
	if err := r.pending(model.DB).Update("state", model.ReservationReleased).Error; err != nil {
		common.SysError("upload reservation release failed; expires automatically")
	}
}

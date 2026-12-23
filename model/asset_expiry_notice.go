package model

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 按用户翻页，同一人的同一空间、同一来源在一轮中只发一条消息。
// 可在首次启用的等待期发送，绝不提前执行清理。
func NotifyExpiringAssets(ctx context.Context, p RetentionPolicy, after int) (int, error) {
	now := time.Now().Unix()
	until := now + int64(p.NoticeDays)*daySeconds
	if !p.AutomaticDue(until) || !StorageTrackingEnabled(DB) || !notificationTypeEnabled(NotificationTypeSystem) {
		return 0, nil
	}
	const pageSize = 50
	db := DB.WithContext(ctx)
	var users []int
	err := noticeCandidates(db, until).Where("user_id > ?", after).
		Distinct("user_id").Order("user_id").Limit(pageSize).Pluck("user_id", &users).Error
	if err != nil {
		return after, err
	}
	for _, user := range users {
		err = db.Transaction(func(tx *gorm.DB) error {
			current, err := readPolicy(tx.Clauses(clause.Locking{Strength: "SHARE"}))
			if err != nil {
				return err
			}
			if current.Revision != p.Revision || !current.Enabled {
				return ErrRetentionConflict
			}
			return notifyAssetOwner(tx, current, user, time.Now().Unix())
		}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return after, err
		}
		after = user
	}
	if len(users) < pageSize {
		return 0, nil
	}
	return after, nil
}

func noticeCandidates(db *gorm.DB, until int64) *gorm.DB {
	return lifecycleCandidates(db, until).
		Where("COALESCE(library_category,'')='' AND NOT "+lifecycleUsed).
		Where("(COALESCE(expiry_notified_at,0)=0 OR expiry_notified_at<GREATEST(COALESCE(last_unreferenced_at,0),"+lifecycleLast+"))").
		Where("(team_id=0 OR EXISTS (SELECT 1 FROM team_member tm WHERE tm.team_id=asset.team_id AND tm.user_id=asset.user_id AND (tm.role=? OR tm.permission<>?)))", TeamRoleOwner, TeamPermViewer)
}

type expiryGroup struct {
	team   int
	source string
}

func expiringGroups(rows []Asset, policy RetentionPolicy, now int64) map[expiryGroup][]int {
	groups := make(map[expiryGroup][]int)
	for _, row := range rows {
		deadline := retentionDeadline(row, 0, policy)
		if deadline <= now || deadline > now+int64(policy.NoticeDays)*daySeconds {
			continue
		}
		key := expiryGroup{row.TeamId, AssetSourceGenerated}
		if row.Source == AssetSourceUpload || row.Source == AssetSourceImport {
			key.source = AssetSourceUpload
		}
		groups[key] = append(groups[key], row.Id)
	}
	return groups
}

func notifyAssetOwner(tx *gorm.DB, p RetentionPolicy, user int, now int64) error {
	var pref UserNotificationPref
	if err := tx.Where("user_id=?", user).Limit(1).Find(&pref).Error; err != nil {
		return err
	}
	if pref.DisabledTypeSet()[NotificationTypeSystem] {
		return nil
	}
	var rows []Asset
	// 和过期筛选一致，计入引用解除后的保护期。行锁和已提醒时间防止多个工作进程重复发送。
	if err := noticeCandidates(tx, now+int64(p.NoticeDays)*daySeconds).
		Select("id, team_id, source, retention_policy, source_expires_at, GREATEST(COALESCE(last_unreferenced_at,0),"+lifecycleLast+") AS last_unreferenced_at").
		Where("user_id=?", user).Order("id").Clauses(clause.Locking{Strength: "UPDATE"}).Find(&rows).Error; err != nil {
		return err
	}
	for key, ids := range expiringGroups(rows, p, now) {
		space, source := "个人空间", "生成历史"
		if key.team > 0 {
			space = "团队空间"
		}
		if key.source == AssetSourceUpload {
			source = "上传记录"
		}
		message := Notification{
			UserId: user, Type: NotificationTypeSystem, CreatedAt: now,
			Title:   fmt.Sprintf("%s有 %d 份素材即将过期", source, len(ids)),
			Content: fmt.Sprintf("你在%s的这些素材将在 %d 天内到期。请在到期前将需要保留的素材收录到资产库。", space, p.NoticeDays),
			Link:    fmt.Sprintf("/assets?source=%s&retention=expiring&team_id=%d", key.source, key.team),
		}
		if err := tx.Create(&message).Error; err != nil {
			return err
		}
		for batch := range slices.Chunk(ids, AssetRemovalLimit) {
			result := tx.Model(&Asset{}).Where("id IN ?", batch).UpdateColumn("expiry_notified_at", now)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != int64(len(batch)) {
				return ErrRetentionConflict
			}
		}
	}
	return nil
}

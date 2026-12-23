package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestExpiryWindowAndGrouping(t *testing.T) {
	p := DefaultRetentionPolicy()
	p.Enabled, p.NoticeDays, p.GraceDays = true, 4, 41
	now := time.Now().Unix()
	row := func(id, team int, source string, days int64) Asset {
		return Asset{Id: id, TeamId: team, Source: source, SourceExpiresAt: now + days*daySeconds, RetentionPolicy: 1}
	}
	recent := row(7, 0, AssetSourceGenerated, 1)
	recent.LastUnreferencedAt = now - 36*daySeconds
	rows := []Asset{
		row(1, 0, AssetSourceGenerated, 4), row(2, 0, AssetSourceCompose, 1),
		row(3, 0, AssetSourceUpload, 2), row(4, 9, AssetSourceImport, 3),
		row(5, 0, AssetSourceGenerated, 5), row(6, 0, AssetSourceGenerated, 0), recent,
	}
	got := expiringGroups(rows, p, now)
	if len(got) != 3 || len(got[expiryGroup{0, AssetSourceGenerated}]) != 2 ||
		len(got[expiryGroup{9, AssetSourceUpload}]) != 1 || len(got[expiryGroup{0, AssetSourceUpload}]) != 1 {
		t.Fatal(got)
	}
	p.AutoAfter = now + 5*daySeconds
	if len(expiringGroups(rows, p, now)) != 0 {
		t.Fatal("ignored minimum notice period after resuming")
	}
	p.NoticeDays = 5
	if len(expiringGroups(rows, p, now)) != 3 {
		t.Fatal("new notice window not applied")
	}
}

func TestExpiryNotifications(t *testing.T) {
	m := cleanupDB(t)
	p := DefaultRetentionPolicy()
	if _, err := NotifyExpiringAssets(context.Background(), p, 0); err != nil {
		t.Fatal(err)
	}
	p.Enabled, p.Revision = true, 7
	now := time.Now().Unix()
	// 开启后还不能清理，但已经进入提醒窗口。
	p.AutoAfter = now + 3*daySeconds
	m.ExpectQuery("SELECT .* FROM .setting.").WillReturnRows(sqlmock.NewRows([]string{"key", "value"}).
		AddRow(NotificationTypesEnabledKey, "task,system"))
	m.ExpectQuery("SELECT DISTINCT .* FROM .asset. .*source_removed_at IS NULL.*library_category.*storage_file_ref.*expiry_notified_at.*team_member.*ORDER BY user_id").
		WillReturnRows(sqlmock.NewRows([]string{"user_id"}).AddRow(8).AddRow(9))
	for _, disabled := range []string{"system", ""} {
		m.ExpectBegin()
		expectLockedQueuePolicy(m, p.Revision, true, p.AutoAfter)
		m.ExpectQuery("SELECT .* FROM .user_notification_pref.").WillReturnRows(sqlmock.NewRows([]string{"disabled_types"}).AddRow(disabled))
		if disabled == "" {
			m.ExpectQuery("SELECT .* FROM .asset. .*expiry_notified_at.*FOR UPDATE").
				WillReturnRows(sqlmock.NewRows([]string{"id", "team_id", "source", "retention_policy", "source_expires_at"}).
					AddRow(11, 0, AssetSourceGenerated, 1, now-daySeconds).
					AddRow(12, 0, AssetSourceCompose, 1, now+daySeconds))
			m.ExpectExec("INSERT INTO .notification.").
				WithArgs(9, NotificationTypeSystem, "生成历史有 2 份素材即将过期", "你在个人空间的这些素材将在 7 天内到期。请在到期前将需要保留的素材收录到资产库。",
					"/assets?source=generated&retention=expiring&team_id=0", 0, sqlmock.AnyArg()).
				WillReturnResult(sqlmock.NewResult(1, 1))
			m.ExpectExec("UPDATE .asset. SET .expiry_notified_at.=.*WHERE id IN").WithArgs(sqlmock.AnyArg(), 11, 12).
				WillReturnResult(sqlmock.NewResult(0, 2))
		}
		m.ExpectCommit()
	}
	if cursor, err := NotifyExpiringAssets(context.Background(), p, 0); err != nil || cursor != 0 {
		t.Fatalf("cursor=%d, err=%v", cursor, err)
	}
}

func TestExpiryMessageFailureRollsBack(t *testing.T) {
	m := cleanupDB(t)
	now := time.Now().Unix()
	failure := errors.New("inbox unavailable")
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .user_notification_pref.").WillReturnRows(sqlmock.NewRows([]string{"disabled_types"}))
	m.ExpectQuery("SELECT .* FROM .asset. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "team_id", "source", "retention_policy", "source_expires_at"}).
		AddRow(11, 2, AssetSourceUpload, 1, now+daySeconds))
	m.ExpectExec("INSERT INTO .notification.").WillReturnError(failure)
	m.ExpectRollback()
	tx := DB.Begin()
	if err := notifyAssetOwner(tx, DefaultRetentionPolicy(), 1, now); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	tx.Rollback()
}

// 用真实 SQL 核对筛选、分组、重复巡检和用户关闭提醒。所有写入随样本事务回滚。
func TestAssetLabExpiryNotifications(t *testing.T) {
	l := newProjectDeleteLab(t)
	p, err := readPolicy(l.tx)
	l.must(err)
	p.Revision++
	p.Enabled, p.AutoAfter = true, 0
	l.must(l.tx.Create(&p).Error)
	u := l.user()
	project := Project{UserId: u, Name: "protected"}
	l.must(l.tx.Create(&project).Error)
	a := l.source(Project{}, u, AssetSourceGenerated)
	b := l.source(Project{}, u, AssetSourceCompose)
	c := l.source(Project{}, u, AssetSourceUpload)
	d := l.source(project, u, AssetSourceGenerated)
	ids := []int{a.Id, b.Id, c.Id, d.Id}
	l.must(l.tx.Model(&Asset{}).Where("id IN ?", ids).
		UpdateColumn("source_expires_at", time.Now().Unix()+daySeconds).Error)
	scan := func() {
		_, err := NotifyExpiringAssets(context.Background(), p, u-1)
		l.must(err)
	}
	_, err = SaveUserNotificationPref(u, []string{NotificationTypeSystem}, false)
	l.must(err)
	scan()
	l.assertCount(&Notification{}, 0, "user_id=?", u)
	_, err = SaveUserNotificationPref(u, nil, false)
	l.must(err)
	scan()
	scan()
	l.assertCount(&Notification{}, 2, "user_id=?", u)
	l.assertCount(&Notification{}, 1, "user_id=? AND title=?", u, "生成历史有 2 份素材即将过期")
	l.assertCount(&Asset{}, 3, "id IN ? AND expiry_notified_at>0", ids)
	l.assertCount(&Asset{}, 1, "id=? AND expiry_notified_at=0", d.Id)
}

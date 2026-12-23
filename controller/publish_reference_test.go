package controller

import (
	"errors"
	"strings"
	"testing"

	"easytv-api/common"
	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
)

// 合成样本：V1 是广场内容、V2 待审、V3 是作者在送审后编辑的草稿。
// 撤销 V2 时只允许清空等待审核的指针，CAS 更新内容不能出现 V1/V3 或作品正文。
func TestPublishedVersionV1PendingV2DraftV3Withdraw(t *testing.T) {
	m := publicationMock(t)
	current := model.Skill{Id: 9, UserId: 2, Status: 1, ReviewStatus: 1, PublishedVersionId: 1, PendingVersionId: 2, DraftVersionId: 3, Title: "V1", Guide: "live", ReviewRevision: 10}
	visible, review, author := current, current, current
	visible.PublicView()
	if visible.Title != "V1" || visible.PendingVersionId != 0 || visible.ReviewStatus != 2 {
		t.Fatalf("public=%+v", visible)
	}
	for _, view := range []struct {
		user, id    int
		kind, title string
		target      *model.Skill
	}{{0, 2, "submitted", "V2", &review}, {2, 3, "draft", "V3", &author}} {
		m.ExpectQuery("SELECT .* FROM .skill_version. WHERE id IN").WithArgs(view.id).WillReturnRows(sqlmock.NewRows([]string{"id", "skill_id", "user_id", "kind", "title"}).AddRow(view.id, 9, 2, view.kind, view.title))
		if err := model.AttachSkillVersions([]*model.Skill{view.target}, view.user); err != nil || view.target.Title != view.title {
			t.Fatal(err, view.target.Title)
		}
	}
	if !author.HasDraft || !author.IsPublished || !review.IsPublished {
		t.Fatal("草稿、送审与线上状态错误")
	}
	read := func(reviewStatus, pending, revision int) {
		m.ExpectQuery("SELECT .* FROM .skill. WHERE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "status", "review_status", "published_version_id", "pending_version_id", "draft_version_id", "review_revision", "title"}).AddRow(9, 2, 1, reviewStatus, 1, pending, 3, revision, "V1"))
	}
	read(1, 2, 10)
	m.ExpectBegin()
	m.ExpectExec("UPDATE .skill. SET .pending_version_id.=.,.review_revision.=.,.review_status.=.,.updated_at.=. WHERE .*COALESCE").
		WithArgs(nil, 11, model.SkillReviewPublished, sqlmock.AnyArg(), 9, 2, 1, 1, 10).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	response := skillResponse(func(c *gin.Context) {
		c.Request.URL.RawQuery = "target=pending&pending_version_id=2"
		WithdrawMySkill(c)
	}, "")
	if !strings.Contains(response, `"success":true`) {
		t.Fatal(response)
	}
	read(2, 0, 11)
	if got := skillResponse(AdminReviewSkill, `{"action":"approve","review_token":"9.v2.0"}`); !strings.Contains(got, "刷新列表") {
		t.Fatal(got)
	}
	read(2, 0, 11)
	m.ExpectQuery("SELECT .* FROM .skill_version. WHERE id IN").WithArgs(3).WillReturnRows(sqlmock.NewRows([]string{"id", "skill_id", "user_id", "kind", "title"}).AddRow(3, 9, 2, "draft", "V3"))
	m.ExpectQuery("SELECT count.* FROM .skill_favorite.").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	if got := skillResponse(GetMySkill, ""); !strings.Contains(got, `"title":"V3"`) || !strings.Contains(got, `"is_published":true`) || !strings.Contains(got, `"has_draft":true`) {
		t.Fatal(got)
	}
}

func samplePublicationWork() *model.Work {
	return &model.Work{Id: 9, UserId: 2, Status: 1, SnapshotId: 8, AssetId: 11, CoverUrl: "/cover", VideoUrl: "/video"}
}

func publicationRows(w *model.Work) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "user_id", "status", "snapshot_id", "asset_id", "cover_url", "video_url"}).
		AddRow(w.Id, w.UserId, w.Status, w.SnapshotId, w.AssetId, w.CoverUrl, w.VideoUrl)
}

func TestPublishedVersionMediaIdentityAndLegacy(t *testing.T) {
	for _, snapshot := range []int{0, 8} {
		w := samplePublicationWork()
		w.SnapshotId = snapshot
		p := model.PublicationOf(w)
		if p.WorkSnapshotId == nil || !p.Matches(w) {
			t.Fatal("空快照和版本 0 不能混同")
		}
		for _, change := range []func(*model.Work){
			func(x *model.Work) { x.SnapshotId++ }, func(x *model.Work) { x.AssetId++ },
			func(x *model.Work) { x.VideoUrl = "/other" }, func(x *model.Work) { x.CoverUrl = "/other" },
		} {
			other := *w
			change(&other)
			if p.Matches(&other) {
				t.Fatalf("版本或媒体变化后沿用了推荐: %+v", other)
			}
			if !(model.WorkPublication{}).Matches(&other) {
				t.Fatal("旧关联不得按新规则补判")
			}
		}
	}
}

func TestPublishedVersionProtectsAgainstReplacement(t *testing.T) {
	m := publicationMock(t)
	for _, handler := range []gin.HandlerFunc{UpdateMyWork, AdminUpdateWork} {
		m.ExpectQuery("SELECT .* FROM .work. WHERE").WillReturnRows(publicationRows(samplePublicationWork()))
		if got := skillResponse(handler, `{"asset_id":99,"video_url":"/other","title":"swap"}`); !strings.Contains(got, "不能直接替换成片") {
			t.Fatal(got)
		}
	}
	if !errors.Is(model.UpdateWorkFields(2, 9, map[string]any{"video_url": "/other"}), model.ErrPublicationChanged) {
		t.Fatal("缺少模型层保护")
	}
	if !errors.Is(model.AdminUpdateWork(9, map[string]any{"asset_id": 10}), model.ErrPublicationChanged) {
		t.Fatal("缺少管理端保护")
	}
}

func TestPublishedVersionCampaignHonorsWithdrawalAndPin(t *testing.T) {
	m := publicationMock(t)
	w := samplePublicationWork()
	entry := &model.CampaignEntry{WorkId: w.Id, UserId: w.UserId, CampaignId: 7, WorkPublication: model.PublicationOf(w)}
	w.SnapshotId++
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .work. .*FOR UPDATE").WithArgs(9).WillReturnRows(publicationRows(w))
	m.ExpectRollback()
	if err := entry.Insert(); !errors.Is(err, model.ErrPublicationChanged) {
		t.Fatal(err)
	}
	m.ExpectBegin()
	m.ExpectExec("UPDATE .campaign_entry. SET .*work_id IN .* FROM .work. WHERE status = .*work_snapshot_id.*work_media_hash.*deleted_at").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectCommit()
	if err := model.UpdateCampaignEntryFields(12, map[string]any{"status": model.CampaignEntryApproved}); !errors.Is(err, model.ErrNotFound) {
		t.Fatal(err)
	}
	// 分页与批量加载之间切换版本，不得把新作品挂到旧投稿上。
	m.ExpectQuery("SELECT count.*work_snapshot_id.*work_media_hash").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	m.ExpectQuery("SELECT .* FROM .campaign_entry. .*work_snapshot_id.*work_media_hash").WillReturnRows(sqlmock.NewRows([]string{"id", "work_id", "user_id", "work_snapshot_id", "work_media_hash"}).AddRow(12, 9, 2, 8, entry.WorkMediaHash))
	m.ExpectQuery("SELECT .* FROM .work. .*status = .*deleted_at").WithArgs(9, 1).WillReturnRows(publicationRows(w))
	for i := 0; i < 2; i++ {
		m.ExpectQuery("SELECT .* FROM .user.").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
	list, _, err := model.GetPublicCampaignEntries(7, "", &common.PageInfo{})
	if err != nil || len(list) > 0 {
		t.Fatalf("list=%v err=%v", list, err)
	}
}

func TestPublishedVersionBannerLinkAndUGC(t *testing.T) {
	m := publicationMock(t)
	w := samplePublicationWork()
	u := &model.UgcSubmission{Id: 1, UserId: 2, WorkId: 9, WorkPublication: model.PublicationOf(w)}
	w.SnapshotId++
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .work. WHERE .*status = .*FOR UPDATE").WithArgs(9, 2, 1).WillReturnRows(publicationRows(w))
	m.ExpectRollback()
	if err := model.ApproveUgcWithBanner(u, map[string]any{"status": 1}); !errors.Is(err, model.ErrPublicationChanged) {
		t.Fatal(err)
	}
	b := &model.Banner{Title: "demo", LinkUrl: "/zh/watch/9/?from=home#top"}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .work. .*FOR UPDATE").WithArgs(9).WillReturnRows(publicationRows(w))
	m.ExpectExec("INSERT INTO .banner. .*link_work_id.*link_work_snapshot_id.*link_work_media_hash").WillReturnResult(sqlmock.NewResult(88, 1))
	m.ExpectCommit()
	if err := b.Insert(); err != nil || b.LinkWorkId != 9 || b.LinkWorkSnapshotId == nil || *b.LinkWorkSnapshotId != 9 {
		t.Fatal(err, b)
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .banner. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "link_url", "link_work_id"}).AddRow(88, b.LinkUrl, 9))
	m.ExpectExec("UPDATE .banner. SET .link_url.=.,.updated_at.=. WHERE").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	if err := model.UpdateBannerFields(model.BannerHome, 88, map[string]any{"link_url": "/watch/9"}); err != nil {
		t.Fatal(err)
	}
	m.ExpectQuery("SELECT .* FROM .banner. .*banner.work_snapshot_id.*banner.work_media_hash.*deleted_at.*link_work_id.*banner.link_work_snapshot_id.*banner.link_work_media_hash.*deleted_at").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	if _, err := model.GetActiveBanners(); err != nil {
		t.Fatal(err)
	}
}

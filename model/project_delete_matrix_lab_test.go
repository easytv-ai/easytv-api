package model

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"easytv-api/common"
	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

// 逐类校验预览和提交两条路径，提交必须重新加锁，不使用预览结果跳过依赖。
func TestProjectDeleteDependencyMatrix(t *testing.T) {
	tables := []string{"storage_reservation", "generation_task", "generation_batch", "media_job", "compose_job", "canvas_timeline"}
	for i, table := range tables {
		t.Run(table, func(t *testing.T) {
			db, m := trackingDB(t)
			for _, lock := range []bool{false, true} {
				for j, dep := range tables[:i+1] {
					query := "SELECT 1 FROM ." + dep + ". WHERE .* LIMIT 1"
					if lock {
						query += " FOR UPDATE"
					}
					rows := sqlmock.NewRows([]string{"1"})
					if j == i {
						rows.AddRow(1)
					}
					m.ExpectQuery(query + "$").WillReturnRows(rows)
				}
				err := checkProjectPurgeDependencies(db, 7, []int{13}, lock)
				want := "active_task"
				if table == "canvas_timeline" {
					want = "locked_timeline"
				}
				plan, other := ProjectBlockPlan(err)
				if !errors.Is(err, ErrProjectPurgeBlocked) || other != nil || !plan.Blocked || plan.ReasonCode != want {
					t.Fatalf("lock=%v reason=%s err=%v", lock, plan.ReasonCode, err)
				}
			}
		})
	}
}

// 仅使用现有隔离联调库。所有数据、预览和业务确认共享回滚事务，文件只检验记录和队列。
type projectDeleteLab struct {
	t  *testing.T
	tx *gorm.DB
}

func newProjectDeleteLab(t *testing.T) projectDeleteLab {
	t.Helper()
	db := labDB(t)
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	old := currentRetention.Load()
	t.Cleanup(func() { tx.Rollback(); currentRetention.Store(old) })
	DB = tx
	t.Setenv("PROJECT_MANUAL_PURGE_DISABLED", "false")
	return projectDeleteLab{t, tx}
}

func (l projectDeleteLab) must(err error) {
	l.t.Helper()
	if err != nil {
		l.t.Fatal(err)
	}
}

func (l projectDeleteLab) user() int {
	u := User{Username: NewTaskNo(), AffCode: NewTaskNo()}
	l.must(l.tx.Create(&u).Error)
	return u.Id
}

func (l projectDeleteLab) canvas(p Project) Canvas {
	c := Canvas{UserId: p.UserId, ProjectId: p.Id, Graph: EmptyCanvasGraph, Name: NewTaskNo()}
	l.must(l.tx.Create(&c).Error)
	return c
}

func (l projectDeleteLab) source(p Project, author int, source string) Asset {
	l.t.Helper()
	key := "project-matrix-" + NewTaskNo()
	a := Asset{UserId: author, TeamId: p.TeamId, ProjectId: p.Id, Source: source, Type: AssetTypeImage, StorageKey: key, Url: "/upload/" + key, Size: 19}
	f, err := BeginStorageFile(l.tx, "local", "lab", "", key)
	l.must(err)
	l.must(FinishStorageFile(l.tx, f.Id, a.Url, digest(key), a.Size, true))
	l.must(a.InsertTx(l.tx))
	l.must(l.tx.First(&a, a.Id).Error)
	if a.FileId != f.Id {
		l.t.Fatal("missing source binding")
	}
	return a
}

func (l projectDeleteLab) preview(p Project, actor int, blocked string) ProjectPurgePlan {
	l.t.Helper()
	plan, err := PreviewProjectPurge(context.Background(), actor, p.TeamId, p.Id)
	l.must(err)
	if plan.ReasonCode != blocked || plan.Blocked != (blocked != "") || (blocked == "") != (plan.Revision != "") {
		l.t.Fatalf("expected block %q, got %+v", blocked, plan)
	}
	return plan
}

func (l projectDeleteLab) assertState(a Asset, p Project, state string, recovering bool) {
	l.t.Helper()
	l.must(DecorateAssetDetail(&a, a.UserId))
	if a.ProjectState != state || a.ProjectRecovering != recovering || a.OriginProjectId != p.Id || a.OriginProjectName != p.Name ||
		(a.ProjectId == p.Id) != (state == "active") || a.SourceRemovedAt != 0 || a.Url == "" || recovering && !a.Protected {
		l.t.Fatalf("source %d expected %s recovering=%v, got %+v", a.Id, state, recovering, a)
	}
}

func (l projectDeleteLab) assertCount(row any, expected int64, where string, args ...any) {
	l.t.Helper()
	var n int64
	l.must(l.tx.Unscoped().Model(row).Where(where, args...).Count(&n).Error)
	if n != expected {
		l.t.Fatalf("%T %s: got %d, want %d", row, where, n, expected)
	}
}

func TestAssetLabProjectDeleteRecoveryMatrix(t *testing.T) {
	l := newProjectDeleteLab(t)
	ctx := context.Background()
	u := l.user()
	p := Project{UserId: u, Name: "recovery"}
	l.must(l.tx.Create(&p).Error)
	first, second := l.canvas(p), l.canvas(p)
	a := l.source(p, u, AssetSourceGenerated)
	b := l.source(p, u, AssetSourceUpload)
	saved := l.source(p, u, AssetSourceGenerated)
	l.must(SetLibraryCategoryTx(l.tx, u, 0, saved.Id, "", "scene", nil))
	stats, err := PreviewProjectTrash(ctx, u, 0, p.Id)
	l.must(err)
	if stats.Generated != 1 || stats.Upload != 1 {
		t.Fatalf("unexpected preview %+v", stats)
	}

	// 管理端回收默认归档，用户选随行仅影响未收录来源。单独的管理员画布恢复不联动项目。
	l.must(AdminTrashProject(p.Id))
	l.assertState(a, p, "deleted", true)
	l.assertState(b, p, "deleted", true)
	l.must(AdminRestoreProject(p.Id))
	l.assertState(a, p, "active", false)
	l.must(TrashProjectInSpace(u, 0, u, p.Id, true))
	l.assertState(a, p, "trashed", true)
	l.assertState(b, p, "trashed", true)
	l.assertState(saved, p, "deleted", true)
	l.must(AdminRestoreCanvas(first.Id))
	l.preview(p, u, "recovery_conflict")
	l.must(AdminRestoreProject(p.Id))
	l.assertCount(&Canvas{}, 2, "project_id=? AND deleted_at IS NULL", p.Id)

	// 用户单画布恢复联动所属项目，不应恢复另一张。二次回收不能抹掉独立批次。
	l.must(TrashProject(u, p.Id))
	previous := l.preview(p, u, "")
	if err := RestoreCanvas(u+1, first.Id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign restore: %v", err)
	}
	l.must(RestoreCanvas(u, first.Id))
	l.assertState(a, p, "active", false)
	l.assertCount(&Canvas{}, 1, "id=? AND deleted_at IS NOT NULL", second.Id)
	l.assertCount(&Project{}, 1, "id=? AND deleted_at IS NULL AND trash_batch='' AND trash_policy=0 AND trash_expires_at=0 AND trash_assets=0", p.Id)
	l.must(TrashProject(u, p.Id))
	l.preview(p, u, "recovery_conflict")
	choices, err := RestoreProjectWithChoices(u, 0, u, p.Id, nil, true)
	if !errors.Is(err, ErrChooseCanvases) || !choices.Independent || len(choices.Choices) != 1 || choices.Choices[0].Id != second.Id {
		t.Fatalf("independent recovery %+v: %v", choices, err)
	}
	l.assertCount(&Project{}, 1, "id=? AND deleted_at IS NOT NULL", p.Id)
	one, err := RestoreProjectWithChoices(u, 0, u, p.Id, []int{}, true)
	l.must(err)
	if one.Restored != 1 {
		t.Fatalf("empty selection restored %d", one.Restored)
	}
	l.assertCount(&Canvas{}, 1, "id=? AND deleted_at IS NOT NULL", second.Id)
	l.must(TrashProject(u, p.Id))
	both, err := RestoreProjectWithChoices(u, 0, u, p.Id, []int{second.Id}, true)
	l.must(err)
	if both.Restored != 2 {
		t.Fatalf("explicit recovery restored %d", both.Restored)
	}
	l.must(TrashProject(u, p.Id))
	if err := ConfirmProjectPurge(ctx, u, 0, p.Id, previous.Revision, true); !errors.Is(err, ErrProjectPurgeChanged) {
		t.Fatalf("old batch accepted: %v", err)
	}
	current := l.preview(p, u, "")
	if current.Canvases != 2 || current.Library != 1 || current.Unused != 2 {
		t.Fatalf("unexpected final plan %+v", current)
	}
	l.must(ConfirmProjectPurge(ctx, u, 0, p.Id, current.Revision, false))
	l.assertCount(&Project{}, 0, "id=?", p.Id)
	l.assertCount(&Canvas{}, 0, "project_id=?", p.Id)
	for _, item := range []Asset{a, b, saved} {
		l.assertState(item, p, "deleted", false)
	}
	l.assertCount(&Asset{}, 1, "id=? AND library_category='scene'", saved.Id)
	if err := RestoreProject(u, p.Id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("restored a purged project: %v", err)
	}
}

func TestAssetLabProjectDeleteTeamMatrix(t *testing.T) {
	for _, actorRole := range []string{"author", "admin"} {
		t.Run(actorRole, func(t *testing.T) {
			l := newProjectDeleteLab(t)
			ctx := context.Background()
			author, admin, peer := l.user(), l.user(), l.user()
			team := Team{OwnerId: peer, Name: "collaboration", Seats: 3}
			l.must(l.tx.Create(&team).Error)
			for _, m := range []TeamMember{
				{TeamId: team.Id, UserId: peer, Role: TeamRoleOwner},
				{TeamId: team.Id, UserId: author, Role: TeamRoleMember, Permission: TeamPermEditor},
				{TeamId: team.Id, UserId: admin, Role: TeamRoleMember, Permission: TeamPermAdmin},
			} {
				l.must(l.tx.Create(&m).Error)
			}
			p := Project{UserId: author, TeamId: team.Id, Name: "team"}
			l.must(l.tx.Create(&p).Error)
			cv := l.canvas(p)
			mine := l.source(p, author, AssetSourceUpload)
			theirs := l.source(p, peer, AssetSourceGenerated)
			comment := ProjectComment{UserId: peer, ProjectId: p.Id, CanvasId: cv.Id, Content: "review"}
			l.must(comment.Insert())
			l.must(TrashProjectInSpace(admin, team.Id, author, p.Id, true))
			l.assertState(mine, p, "trashed", true)
			l.assertState(theirs, p, "deleted", true)
			l.preview(p, admin, "ownership")
			_, err := RestoreProjectInSpace(admin, team.Id, author, p.Id, nil)
			l.must(err)
			l.must(DeleteProjectComment(comment.Id))
			l.must(TrashProjectInSpace(author, team.Id, author, p.Id, false))
			adminPlan := l.preview(p, admin, "")
			authorPlan := l.preview(p, author, "")
			if adminPlan.Unused != 0 || authorPlan.Unused != 1 || authorPlan.Total != 2 {
				t.Fatalf("wrong purge scope admin=%+v author=%+v", adminPlan, authorPlan)
			}
			if err := ConfirmProjectPurge(ctx, admin, team.Id, p.Id, authorPlan.Revision, true); !errors.Is(err, ErrProjectPurgeChanged) {
				t.Fatalf("used author preview as admin: %v", err)
			}
			list := func(managed bool, want int64) {
				t.Helper()
				rows, total, err := ListTrashProjects(admin, team.Id, managed, &common.PageInfo{Page: 1, PageSize: 10})
				l.must(err)
				if total != want || int64(len(rows)) != want || want > 0 && rows[0].Id != p.Id {
					t.Fatalf("unexpected admin trash (%v): %d %v", managed, total, rows)
				}
			}
			list(false, 0)
			list(true, 1)
			change := func(permission string) {
				l.must(l.tx.Model(&TeamMember{}).Where("user_id=? AND team_id=?", admin, team.Id).Update("permission", permission).Error)
			}
			for _, perm := range []string{TeamPermEditor, TeamPermViewer} {
				change(perm)
				list(true, 0)
				if err := ConfirmProjectPurge(ctx, admin, team.Id, p.Id, adminPlan.Revision, false); !errors.Is(err, ErrNotFound) {
					t.Fatalf("%s purged after demotion: %v", perm, err)
				}
				if _, err := RestoreProjectInSpace(admin, team.Id, author, p.Id, nil); !errors.Is(err, ErrNotFound) {
					t.Fatalf("%s restored after demotion: %v", perm, err)
				}
			}
			change(TeamPermAdmin)
			actor := author
			if actorRole == "admin" {
				actor = admin
				l.must(RemoveTeamMember(team.Id, author))
				if _, err := PreviewProjectPurge(ctx, author, team.Id, p.Id); !errors.Is(err, ErrNotFound) {
					t.Fatalf("former member retained access: %v", err)
				}
			}
			plan := l.preview(p, actor, "")
			ids, err := ConfirmProjectFilePurge(ctx, actor, team.Id, p.Id, plan.Revision, func(StorageFile) bool { return true })
			l.must(err)
			l.assertCount(&Project{}, 0, "id=?", p.Id)
			l.assertCount(&ProjectComment{}, 0, "id=?", comment.Id)
			l.assertState(theirs, p, "deleted", false)
			l.assertCount(&StorageFile{}, 1, "id=? AND state=?", theirs.FileId, FileReady)
			if actorRole == "author" {
				if !slices.Equal(ids, []int{mine.FileId}) {
					t.Fatalf("author queued %v", ids)
				}
				l.assertCount(&Asset{}, 0, "id=?", mine.Id)
			} else {
				if len(ids) != 0 {
					t.Fatalf("admin queued other users' files %v", ids)
				}
				l.assertState(mine, p, "deleted", false)
			}
		})
	}
}

func TestAssetLabProjectDeleteDraftAndLegacyMatrix(t *testing.T) {
	l := newProjectDeleteLab(t)
	ctx := context.Background()
	u := l.user()
	p, other := Project{UserId: u, Name: "origin"}, Project{UserId: u, Name: "other"}
	l.must(l.tx.Create(&p).Error)
	l.must(l.tx.Create(&other).Error)
	cv, external := l.canvas(p), l.canvas(other)
	local, shared := l.source(p, u, AssetSourceUpload), l.source(p, u, AssetSourceUpload)
	for _, pair := range [][2]int{{cv.Id, local.Id}, {external.Id, shared.Id}} {
		missing, err := HoldDraftAssets(ctx, u, 0, pair[0], []int{pair[1]})
		l.must(err)
		if len(missing) != 0 {
			t.Fatal("draft hold not established")
		}
	}
	// 未直接标注项目的旧产物允许通过画布恢复来源，但不授权提前清掉文件。
	legacy := l.source(Project{}, u, AssetSourceGenerated)
	task := GenerationTask{TaskNo: NewTaskNo(), UserId: u, CanvasId: cv.Id, Type: TaskTypeImage, Status: TaskStatusSucceeded, ResultAssetId: legacy.Id, ResultUrl: legacy.Url}
	l.must(l.tx.Create(&task).Error)
	expired := l.source(p, u, AssetSourceUpload)
	now := time.Now().Unix()
	l.must(l.tx.Model(&expired).UpdateColumns(map[string]any{"source_removed_at": now - 60*daySeconds, "source_remove_reason": "expired", "last_unreferenced_at": now - 50*daySeconds}).Error)
	l.must(TrashProjectInSpace(u, 0, u, p.Id, true))
	l.assertState(legacy, p, "trashed", true)
	plan := l.preview(p, u, "")
	if plan.Unused != 1 || plan.Total != 3 {
		t.Fatalf("incorrect draft or legacy scope %+v", plan)
	}
	ids, err := ConfirmProjectFilePurge(ctx, u, 0, p.Id, plan.Revision, func(StorageFile) bool { return true })
	l.must(err)
	if !slices.Equal(ids, []int{local.FileId}) {
		t.Fatalf("unexpected pending files %v", ids)
	}
	l.assertCount(&StorageFileRef{}, 0, "owner_type='canvas_draft' AND owner_id=?", cv.Id)
	l.assertCount(&StorageFileRef{}, 1, "owner_type='canvas_draft' AND owner_id=? AND asset_id=?", external.Id, shared.Id)
	l.assertCount(&Asset{}, 1, "id=? AND project_id=0 AND source_remove_reason='expired' AND last_unreferenced_at>=?", expired.Id, now)
	l.assertState(legacy, p, "deleted", false)
	l.assertState(shared, p, "deleted", false)
	l.assertCount(&StorageFile{}, 3, "id IN ? AND state=?", []int{legacy.FileId, shared.FileId, expired.FileId}, FileReady)
}

// 模拟预览和确认之间数据库出现新依赖。每轮回到同一份干净预览，避免前一个阻塞项遮住后一个。
func TestAssetLabProjectDeletePendingMatrix(t *testing.T) {
	l := newProjectDeleteLab(t)
	u := l.user()
	p := Project{UserId: u, Name: "concurrent changes"}
	l.must(l.tx.Create(&p).Error)
	cv := l.canvas(p)
	l.must(TrashProject(u, p.Id))
	before := l.preview(p, u, "")
	for _, tc := range []struct {
		name, reason string
		row          any
	}{
		{"reservation", "active_task", &StorageReservation{RequestHash: digest(NewTaskNo()), UserId: u, ProjectId: p.Id, State: ReservationHeld, ExpiresAt: time.Now().Unix() + 600}},
		{"generation", "active_task", &GenerationTask{TaskNo: NewTaskNo(), UserId: u, ProjectId: p.Id, Status: TaskStatusPending, Type: TaskTypeImage}},
		{"paused_batch", "active_task", &GenerationBatch{UserId: u, CanvasId: cv.Id, Status: BatchPaused}},
		{"media", "active_task", &MediaJob{UserId: u, ProjectId: p.Id, Status: MediaStatusRunning, Params: "{}"}},
		{"compose", "active_task", &ComposeJob{UserId: u, CanvasId: cv.Id, Status: ComposeStatusQueued, Clips: "[]"}},
		{"timeline", "locked_timeline", &CanvasTimeline{UserId: u, CanvasId: cv.Id, Locked: true, Data: "{}"}},
	} {
		t.Log(tc.name)
		l.must(l.tx.SavePoint("clean_project_preview").Error)
		l.must(l.tx.Create(tc.row).Error)
		l.preview(p, u, tc.reason)
		err := ConfirmProjectPurge(context.Background(), u, 0, p.Id, before.Revision, false)
		if !errors.Is(err, ErrProjectPurgeBlocked) {
			t.Fatalf("%s did not block stale confirmation: %v", tc.name, err)
		}
		l.assertCount(&Project{}, 1, "id=? AND deleted_at IS NOT NULL", p.Id)
		l.assertCount(&Canvas{}, 1, "id=? AND deleted_at IS NOT NULL", cv.Id)
		l.must(l.tx.RollbackTo("clean_project_preview").Error)
	}
	l.must(ConfirmProjectPurge(context.Background(), u, 0, p.Id, before.Revision, false))
	l.assertCount(&Project{}, 0, "id=?", p.Id)
}

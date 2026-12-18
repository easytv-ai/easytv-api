package model

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/joho/godotenv"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestAssetLabRejectsNonLocalDatabases(t *testing.T) {
	for _, s := range []string{"assetlab@tcp(10.0.0.1:3306)/easytv_asset_lab", "assetlab@tcp(127.0.0.1:3306)/easytv", "assetlab@tcp(localhost:3306)/easytv_asset_lab", ""} {
		if isAssetLabDSN(s) {
			t.Fatal("unsafe lab DSN accepted")
		}
	}
	if !isAssetLabDSN("assetlab@tcp(127.0.0.1:33378)/easytv_asset_lab") {
		t.Fatal("local fixture rejected")
	}
}

func TestTaskUsageIsBoundToMembershipAndMonth(t *testing.T) {
	u := TaskUsage{TaskId: 4, UserId: 5, MemberId: 7, TeamId: 9, PayerId: 2, Period: 10}
	task := GenerationTask{Id: 4, UserId: 5, TeamId: 9, PayerId: 2}
	m := TeamMember{Id: 7, UserId: 5, TeamId: 9, Role: TeamRoleMember}
	if !u.CanChargeMember(&task, &m, 10) || u.CanChargeMember(&task, &m, 11) {
		t.Fatal("period mismatch")
	}
	m.TeamId = 3
	if u.CanChargeMember(&task, &m, 10) {
		t.Fatal("charged another team")
	}
	m.TeamId = 9
	m.Id = 8
	if u.CanChargeMember(&task, &m, 10) {
		t.Fatal("charged new membership")
	}
}

func labDB(t *testing.T) *gorm.DB {
	t.Helper()
	root := os.Getenv("EASYTV_ASSET_LAB")
	if root == "" {
		t.Skip("requires local lab")
	}
	cfg, err := godotenv.Read(filepath.Join(root, "lab.env"))
	if err != nil || !isAssetLabDSN(cfg["SQL_DSN"]) {
		t.Fatal("invalid lab")
	}
	db, err := gorm.Open(mysql.Open(cfg["SQL_DSN"]), &gorm.Config{})
	if err != nil {
		t.Fatal("lab database unavailable")
	}
	if err := RegisterStorageTracking(db); err != nil {
		t.Fatal(err)
	}
	old := DB
	DB = db
	t.Cleanup(func() { DB = old; s, _ := db.DB(); s.Close() })
	return db
}

// The transaction is always rolled back. No provider, wallet or payment
// gateway participates in this test.
func TestAssetLabSettlement(t *testing.T) {
	db := labDB(t)
	tx := db.Begin()
	defer tx.Rollback()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	owner := 1234500
	team := Team{OwnerId: owner, Name: "test"}
	must(tx.Create(&team).Error)
	member := TeamMember{TeamId: team.Id, UserId: owner + 1, Role: TeamRoleMember, Permission: TeamPermEditor, JoinedAt: time.Now().Unix()}
	must(tx.Create(&member).Error)
	skill := Skill{UserId: owner + 2, Title: "local", ReviewStatus: SkillReviewPublished, Status: SkillStatusOn, RevenueShare: 0.25}
	must(tx.Create(&skill).Error)
	task := GenerationTask{TaskNo: NewTaskNo(), UserId: member.UserId, PayerId: owner, TeamId: team.Id, SkillId: skill.Id, Status: TaskStatusPending, PointsFrozen: 100}
	must(tx.Create(&task).Error)
	usage, err := FreezeUsage(tx, &task, owner, 100, 0.1)
	must(err)
	if n, e := ReservedInPeriod(tx, usage); e != nil || n != 100 {
		t.Fatalf("reserved %d: %v", n, e)
	}
	// A partial refund reduces the settlement and the author's share.
	task.PointsFrozen = 80
	must(tx.Model(&skill).Update("status", SkillStatusOff).Error)
	must(tx.Model(&member).Update("team_id", team.Id+1).Error)
	paid, err := SettleUsage(tx, &task)
	must(err)
	if paid.Share != 20 || paid.Settled != 80 {
		t.Fatal("failed to pin submission rate and net amount")
	}
	if _, err = SettleUsage(tx, &task); !errors.Is(err, ErrTaskStatus) {
		t.Fatal("duplicate settlement accepted")
	}
	var m TeamMember
	must(tx.First(&m, member.Id).Error)
	if m.PointsUsed != 0 {
		t.Fatal("late completion charged new team")
	}
	var count int64
	must(tx.Model(&PromoterBill{}).Where("ref_type=? AND ref_id=? AND biz_type=?", PromoterBillRefTypeTask, task.Id, PromoterBillTypeSkillRevenue).Count(&count).Error)
	if count != 1 {
		t.Fatal("incorrect settlement count")
	}
}

func TestAssetLabConcurrentBinding(t *testing.T) {
	db := labDB(t)
	// Create isolated fixtures only. Either the new binding wins and the
	// source remains active, or trash wins and binding must fail.
	for i := 0; i < 4; i++ {
		a := Asset{UserId: 1234567, Name: "lab-lock", Url: "/upload/lab-" + NewTaskNo(), Type: AssetTypeImage, Source: AssetSourceUpload}
		if err := a.InsertTx(db); err != nil {
			t.Fatal(err)
		}
		graph := `{"nodes":[{"data":{"assetId":` + strconv.Itoa(a.Id) + `}}]}`
		c := Canvas{UserId: a.UserId, Name: "lab-lock", Graph: graph, Version: 1}
		start := make(chan struct{})
		saved := make(chan error, 1)
		go func() { <-start; saved <- db.Create(&c).Error }()
		close(start)
		result, err := TrashUserAssets(a.UserId, 0, []int{a.Id})
		bindErr := <-saved
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Trashed) == 1 {
			if !errors.Is(bindErr, ErrAssetInTrash) {
				t.Fatalf("race missed: %v", bindErr)
			}
			if err := db.Unscoped().Model(&Asset{}).Where("id = ?", a.Id).Update("deleted_at", nil).Error; err != nil {
				t.Fatal(err)
			}
		} else if bindErr != nil || len(result.Protected) != 1 {
			t.Fatalf("unexpected outcomes: %v %v", bindErr, result)
		}
	}
}

// All fixtures live in an outer transaction. The business operations below
// run as savepoints and may fail without losing the prior fixture state.
func TestAssetLabProjectLifecycle(t *testing.T) {
	db := labDB(t)
	tx := db.Begin()
	defer tx.Rollback()
	DB = tx
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(tx.Error)
	const uid = 1234581
	p := Project{UserId: uid, Name: "lab project"}
	must(tx.Create(&p).Error)
	first := Canvas{UserId: uid, ProjectId: p.Id, Graph: EmptyCanvasGraph, ShareEnabled: true, ShareToken: "old-first"}
	second := Canvas{UserId: uid, ProjectId: p.Id, Graph: EmptyCanvasGraph, ShareEnabled: true, ShareToken: "old-second"}
	must(tx.Create(&first).Error)
	must(tx.Create(&second).Error)
	must(TrashCanvas(uid, first.Id))
	must(TrashProject(uid, p.Id))
	must(AdminRestoreProject(p.Id))
	var rows []Canvas
	must(tx.Where("project_id = ?", p.Id).Find(&rows).Error)
	if len(rows) != 1 || rows[0].Id != second.Id || rows[0].ShareEnabled || rows[0].ShareToken != "" {
		t.Fatal("project restoration reopened an unrelated canvas or an old share")
	}
	must(RestoreCanvas(uid, first.Id))
	var restored Canvas
	must(tx.First(&restored, first.Id).Error)
	if restored.ShareEnabled || restored.ShareToken != "" {
		t.Fatal("individual restore reopened old share")
	}
	team := Team{OwnerId: uid + 1, Name: "lab"}
	must(tx.Create(&team).Error)
	m := TeamMember{UserId: uid, TeamId: team.Id, Role: TeamRoleMember, Permission: TeamPermEditor}
	must(tx.Create(&m).Error)
	a := Asset{ProjectId: p.Id, UserId: uid, Url: "/upload/lab-" + NewTaskNo(), Size: 150, Type: AssetTypeImage, Source: AssetSourceUpload}
	must(a.InsertTx(tx))
	move := func(target int, revision string, preview bool) (*ProjectMovePlan, error) {
		return ProjectMove(context.Background(), uid, p.Id, target, revision, preview)
	}
	plan, err := move(team.Id, "", true)
	must(err)
	if !plan.CanMove || plan.AdditionalBytes != 150 || plan.MovableCount != 1 {
		t.Fatalf("unexpected plan %+v", plan)
	}
	_, err = SetCanvasShare(uid, first.Id, true)
	must(err)
	if _, err = move(team.Id, plan.Revision, false); !errors.Is(err, ErrProjectMoveChanged) {
		t.Fatalf("stale preview accepted: %v", err)
	}
	plan, err = move(team.Id, "", true)
	must(err)
	_, err = move(team.Id, plan.Revision, false)
	must(err)
	var moved Asset
	must(tx.First(&moved, a.Id).Error)
	must(tx.First(&restored, first.Id).Error)
	if moved.TeamId != team.Id || restored.ShareToken != "" || restored.ShareEnabled {
		t.Fatal("move lost asset or retained old share")
	}
	// A teammate's input must not leave the team with a returning author.
	b := Asset{TeamId: team.Id, UserId: uid + 1, Url: "/upload/lab-" + NewTaskNo(), Type: AssetTypeImage, Source: AssetSourceUpload}
	must(b.InsertTx(tx))
	must(tx.Model(&restored).Update("graph", `{"nodes":[{"assetId":`+strconv.Itoa(b.Id)+`}]}`).Error)
	plan, err = move(0, "", true)
	must(err)
	if plan.CanMove || plan.ReplacementCount == 0 {
		t.Fatal("unlicensed teammate media escaped project move guard")
	}
	if _, err = move(0, plan.Revision, false); !errors.Is(err, ErrProjectMoveBlocked) {
		t.Fatalf("expected blocked move, got %v", err)
	}
}

func TestAssetLabComposeAndIndependentGrant(t *testing.T) {
	tx := labDB(t).Begin()
	DB = tx
	defer tx.Rollback()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(tx.Error)
	const uid = 1234578
	makeInput := func(kind string) Asset {
		key := "lab-" + NewTaskNo()
		a := Asset{UserId: uid, Type: kind, Size: 14, Url: "/upload/" + key, StorageKey: key}
		f, err := BeginStorageFile(tx, "local", "synthetic", "", key)
		must(err)
		must(FinishStorageFile(tx, f.Id, a.Url, digest(key), a.Size, true))
		must(a.InsertTx(tx))
		must(tx.First(&a, a.Id).Error)
		if a.FileId != f.Id {
			t.Fatal("file identity lost")
		}
		return a
	}
	clip, voice, bgm := makeInput(AssetTypeVideo), makeInput(AssetTypeAudio), makeInput(AssetTypeAudio)
	data, err := json.Marshal([]ComposeClip{{AssetId: clip.Id, VoiceAssetId: voice.Id}})
	must(err)
	job := ComposeJob{UserId: uid, Status: ComposeStatusQueued, Clips: string(data), BgmAssetId: bgm.Id, BgmVolume: 0.2}
	must(tx.Create(&job).Error)
	ids := []int{clip.Id, voice.Id, bgm.Id}
	for _, status := range []int{ComposeStatusQueued, ComposeStatusRunning} {
		must(tx.Model(&job).Update("status", status).Error)
		result, err := TrashUserAssets(uid, 0, ids)
		must(err)
		if len(result.Protected) != 3 || len(result.Trashed) != 0 {
			t.Fatalf("active composition lost input: %+v", result)
		}
	}
	must(tx.Model(&job).Update("status", ComposeStatusDone).Error)
	copyRow := Asset{UserId: uid, TeamId: 987654, Source: AssetSourceImport, ImportFrom: clip.Id, FileId: clip.FileId, Url: clip.Url, Type: clip.Type}
	must(copyRow.InsertTx(tx))
	result, err := TrashUserAssets(uid, 0, ids)
	must(err)
	if len(result.Trashed) != 3 {
		t.Fatalf("completed job retained strong input guard: %+v", result)
	}
	var grant AssetGrant
	must(tx.Where("asset_id = ?", copyRow.Id).First(&grant).Error)
	if !grant.Active || grant.TeamId != copyRow.TeamId {
		t.Fatal("original trash revoked independent grant")
	}
	team, err := SpaceStorage(uid, copyRow.TeamId)
	must(err)
	if team.TrackedBytes != clip.Size || team.LegacyBytes != 0 {
		t.Fatalf("unexpected team storage %+v", team)
	}
	for _, id := range ids {
		must(RestoreAsset(uid, 0, id))
	}
	result, err = TrashUserAssets(uid, copyRow.TeamId, []int{copyRow.Id})
	must(err)
	if len(result.Trashed) != 1 {
		t.Fatal("team copy could not be moved to trash")
	}
	must(tx.Where("asset_id = ?", copyRow.Id).First(&grant).Error)
	if grant.Active {
		t.Fatal("team trash did not revoke copy grant")
	}
	var src Asset
	must(tx.First(&src, clip.Id).Error)
	if src.FileId != clip.FileId {
		t.Fatal("team copy changed original")
	}
}

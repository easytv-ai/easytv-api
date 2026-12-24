package model

import (
	"os"
	"testing"

	"easytv-api/common"
	"gorm.io/gorm"
)

func TestAssetNames(t *testing.T) {
	task := GenerationTask{Id: 12, TaskNo: "GT123456789AbCd", TeamId: 0, CanvasId: 1, NodeId: "video-4", Type: "video", Prompt: "红船漂流，水面波纹"}
	a := Asset{Name: task.TaskNo + ".mp4"}
	a.setNodeName(&task, nodeNaming{Label: "Seedance 2.0"}, &Asset{})
	if a.Name != "红船漂流 · V01.mp4" || a.NameManual {
		t.Fatal(a)
	}
	b := Asset{Name: "定稿.mp4"}
	b.setNodeName(&task, nodeNaming{Title: "靠岸"}, &a)
	if b.Name != "定稿.mp4" || !b.NameManual || b.NodeName != "靠岸" || b.NodeVersion != 2 {
		t.Fatal(b)
	}
	task.TeamId = 7
	if got := (nodeNaming{Label: "视频节点 3"}).base(&task); got != "视频 3" {
		t.Fatal(got)
	}
}

func TestAssetNamingMySQL(t *testing.T) {
	if os.Getenv("EASYTV_NAME_LAB") != "1" {
		t.Skip("requires isolated MySQL asset lab")
	}
	old := DB
	if err := InitAssetLabDB(); err != nil {
		t.Fatal(err)
	}
	defer func() { DB = old }()
	db := DB.Session(&gorm.Session{SkipHooks: true})
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	user := int(common.GetTimestamp() % 1000000000)
	graph := `{"nodes":[{"id":"video-1","data":{"kind":"video","title":"靠岸","label":"视频节点 1"}}]}`
	cv := Canvas{UserId: user, Graph: graph}
	check(db.Create(&cv).Error)
	var assets []Asset
	for n := 1; n <= 3; n++ {
		no := NewTaskNo()
		task := GenerationTask{UserId: user, CanvasId: cv.Id, NodeId: "video-1", TaskNo: no, Type: "video", Status: "succeeded", Prompt: "红纸船漂流", ResultUrl: "/test/" + no + ".mp4"}
		check(db.Create(&task).Error)
		a := Asset{UserId: user, TaskId: task.Id, Name: no + ".mp4", Url: task.ResultUrl, Source: "generated", Type: "video"}
		if n < 3 {
			if n == 2 {
				a.Name = "手动.mp4"
				a.TaskId = 0
			}
			check(db.Create(&a).Error)
		} else {
			check(backfillAssetNames(db))
			check(backfillAssetNames(db))
			check(db.Transaction(func(tx *gorm.DB) error { return InsertGenerationAsset(tx, &task, &a) }))
		}
		check(db.Model(&task).Update("result_asset_id", a.Id).Error)
		assets = append(assets, a)
	}
	check(RenameAsset(user, 0, assets[0].Id, "独立名称"))
	newGraph := `{"nodes":[{"id":"video-1","data":{"kind":"video","title":"漂远"}}]}`
	check(db.Transaction(func(tx *gorm.DB) error {
		_, _, err := saveCanvasTx(tx, user, cv.Id, cv.Version, map[string]any{"graph": newGraph}, nil)
		return err
	}))
	check(db.Transaction(func(tx *gorm.DB) error {
		_, _, err := saveCanvasTx(tx, user, cv.Id, cv.Version, map[string]any{"graph": graph}, nil)
		if err != ErrCanvasVersionConflict {
			t.Fatalf("stale rename: %v", err)
		}
		return nil
	}))
	info, err := AssetNames(user, 0, []int{assets[0].Id, assets[1].Id, assets[2].Id})
	check(err)
	want := []string{"独立名称", "手动.mp4", "漂远 · V03.mp4"}
	if len(info) != 3 {
		t.Fatal(len(info))
	}
	for _, a := range info {
		if a.NodeVersion <= 0 || a.Name != want[a.NodeVersion-1] || a.NodeName != "漂远" {
			t.Fatalf("%+v", a)
		}
	}
	filter := AssetFilter{Space: true, UserId: user, Source: "generated", GroupVersions: true, Keyword: "漂远"}
	page := &common.PageInfo{Page: 1, PageSize: 1}
	list, count, err := GetAssets(filter, page)
	check(err)
	if count != 1 || len(list) != 1 || list[0].VersionCount != 3 {
		t.Fatalf("versions: %v %d", list, count)
	}
	filter.GroupVersions = false
	filter.VersionsOf = list[0].Id
	page.Page = 2
	list, count, err = GetAssets(filter, page)
	check(err)
	if count != 3 || len(list) != 1 || list[0].Name != "手动.mp4" {
		t.Fatal(count, list)
	}
	filter.UserId++
	filter.VersionsOf = 0
	_, count, err = GetAssets(filter, page)
	check(err)
	if count != 0 {
		t.Fatal("cross-space result")
	}
	upload := Asset{UserId: user, Name: "原文件.mp4", Source: "upload", Type: "video"}
	check(db.Create(&upload).Error)
	check(RenameAsset(user, 0, upload.Id, "第一稿"))
	check(RenameAsset(user, 0, upload.Id, "最终稿"))
	check(db.First(&upload, upload.Id).Error)
	if upload.OriginalName != "原文件.mp4" || upload.Name != "最终稿" || !upload.NameManual {
		t.Fatal(upload)
	}
	hidden, err := AssetNames(user+1, 0, []int{upload.Id})
	check(err)
	if len(hidden) > 0 {
		t.Fatal("metadata visibility")
	}
}

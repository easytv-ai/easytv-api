package service

import (
	"slices"
	"strings"
	"testing"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestSubjectTaskUsesLockedAppearance(t *testing.T) {
	mock := agentTestDB(t)
	mock.ExpectQuery("SELECT .* FROM .subject. ").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "version", "kind", "name", "voice_asset_id"}).
		AddRow(1, 7, 1, "character", "小李", 90).
		AddRow(5, 7, 3, "character", "新版", 91))
	looks := []byte(`[{"name":"夜装","look":"深蓝色","refs":[{"asset_id":2},{"asset_id":4},{"asset_id":6}]}]`)
	mock.ExpectQuery("SELECT .* FROM .subject_version. ").WillReturnRows(sqlmock.NewRows([]string{"version", "name", "kind", "look", "looks", "voice_asset_id"}).
		AddRow(2, "小周", "character", "短发", looks, 89))
	for _, id := range []int{2, 4, 89} {
		kind := "image"
		if id == 89 {
			kind = "audio"
		}
		mock.ExpectQuery("SELECT .* FROM .asset. ").WithArgs(id, 7).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "type"}).AddRow(id, 7, kind))
	}
	prompt, inputs, used := ApplySubjectsToTask(7, 0, []int{5, 1, 5}, "奔跑", "[]", SubjectTaskOptions{
		Versions:   map[int]int{5: 2},
		Looks:      map[string]string{"5": "夜装"},
		AllowVoice: func(roles []string) bool { return slices.Equal(roles, []string{"character", "character"}) },
	})
	if !slices.Equal(used, []int{5, 1}) || !strings.Contains(prompt, "小周：短发，造型：夜装（深蓝色）") {
		t.Fatalf("unexpected prompt or order %q %v", prompt, used)
	}
	if inputs != `[{"asset_id":2,"role":"character"},{"asset_id":4,"role":"character"},{"asset_id":89,"role":"reference_audio"}]` {
		t.Fatalf("unexpected inputs %s", inputs)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSubjectTaskKeepsExplicitAudio(t *testing.T) {
	mock := agentTestDB(t)
	mock.ExpectQuery("SELECT .* FROM .subject. ").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "kind", "name", "voice_asset_id"}).AddRow(1, 7, "character", "小李", 9))
	original := `[{"asset_id":16,"role":"reference_audio"}]`
	_, inputs, _ := ApplySubjectsToTask(7, 0, []int{1}, "", original, SubjectTaskOptions{AllowVoice: func([]string) bool {
		t.Fatal("manual audio should bypass model lookup")
		return true
	}})
	if inputs != original {
		t.Fatal(inputs)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSubjectTaskRejectsWrongSpaceOrType(t *testing.T) {
	mock := agentTestDB(t)
	subject := &model.Subject{UserId: 7, TeamId: 5}
	for _, asset := range []struct {
		team int
		kind string
		want bool
	}{{5, "image", true}, {0, "image", false}, {8, "image", false}, {5, "video", false}} {
		mock.ExpectQuery("SELECT .* FROM .asset. ").WithArgs(9, 7).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "type"}).AddRow(9, 7, asset.team, asset.kind))
		if got := subjectAssetAvailable(subject, 9, model.AssetTypeImage); got != asset.want {
			t.Errorf("team=%d type=%s got %t", asset.team, asset.kind, got)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSubjectAppearanceFallsBackToDefaultRefs(t *testing.T) {
	s := &model.Subject{Refs: `[{"asset_id":3}]`, Look: "短发"}
	s.Looks = []byte(`[{"name":"运动装","look":"长袖"}]`)
	for _, name := range []string{"", "未知", "运动装"} {
		refs, desc := subjectAppearance(s, name)
		if len(refs) != 1 || refs[0].AssetId != 3 || strings.Contains(desc, "长袖") != (name == "运动装") {
			t.Errorf("%s: %v %q", name, refs, desc)
		}
	}
}

func TestSubjectAssetRefsIncludeVoiceAndLooks(t *testing.T) {
	mock := agentTestDB(t)
	mock.ExpectQuery("SELECT .* FROM .canvas. ").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery("SELECT .* FROM .subject. .*voice_asset_id.*looks LIKE").WillReturnRows(sqlmock.NewRows([]string{"id", "name", "voice_asset_id", "looks"}).
		AddRow(1, "音色", 7, nil).
		AddRow(2, "造型", 0, []byte(`[{"refs":[{"asset_id":7}]}]`)).
		AddRow(3, "前缀命中", 0, []byte(`[{"refs":[{"asset_id":70}]}]`)))
	mock.ExpectQuery("SELECT .* FROM .work. ").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery("SELECT .* FROM .canvas_timeline. ").WillReturnRows(sqlmock.NewRows([]string{"canvas_id"}))
	refs, err := FindAssetRefs(4, 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 || refs[0].Id != 1 || refs[1].Id != 2 {
		t.Fatalf("unexpected references %+v", refs)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

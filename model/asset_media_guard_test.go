package model

import (
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestTemporaryMediaRechecksCollectionUnderLock(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	SwapDBForTest(db)
	t.Cleanup(func() { SwapDBForTest(old) })
	m.ExpectBegin()
	m.ExpectQuery("SELECT .*source.*purpose.*library_category.* FROM .asset. WHERE .*user_id = .*team_id = .*ORDER BY id FOR UPDATE").
		WithArgs(1, 3, 7, 8, 9, 10).
		WillReturnRows(sqlmock.NewRows([]string{"id", "source", "purpose", "library_category"}).
			AddRow(7, "media", nil, "style"). // 发现候选后才被收录
			AddRow(8, "media", "auxiliary", nil).
			AddRow(9, "import", "project", nil).
			AddRow(10, "media", nil, nil))
	// 只对旧版未收录的加工文件继续做全部引用检查。
	m.ExpectQuery("SELECT DISTINCT .* FROM .storage_file_ref. WHERE ").WithArgs(10, true, true).
		WillReturnRows(sqlmock.NewRows([]string{"asset_id"}).AddRow(10))
	m.ExpectCommit()
	if err := TrashTemporaryMedia(1, 3, []int{7, 8, 9, 10}); err != nil {
		t.Fatal(err)
	}

	// 用户仍可显式发起对收录素材的移除，但不能绕过强引用。
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*FOR UPDATE").WithArgs(1, 3, 7).
		WillReturnRows(sqlmock.NewRows([]string{"id", "source", "library_category"}).AddRow(7, "media", "style"))
	m.ExpectQuery("SELECT DISTINCT .* FROM .storage_file_ref. WHERE ").WithArgs(7, true, true).
		WillReturnRows(sqlmock.NewRows([]string{"asset_id"}).AddRow(7))
	m.ExpectCommit()
	if err := DeleteUserAsset(1, 3, 7); !errors.Is(err, ErrAssetProtected) {
		t.Fatalf("manual deletion: %v", err)
	}
}

func TestAuxiliaryMediaProtectedWithoutIndexedReferences(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	SwapDBForTest(db)
	t.Cleanup(func() { SwapDBForTest(old) })
	rows := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "source", "purpose"}).AddRow(7, "import", "auxiliary")
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .*purpose.* FROM .asset. WHERE .*ORDER BY id$").WithArgs(1, 0, 7, 8).WillReturnRows(rows())
	m.ExpectCommit()
	preview, err := PreviewUserAssets(1, 0, []int{7, 8})
	if err != nil || len(preview.Protected) != 1 || preview.Protected[0] != 7 || len(preview.Missing) != 1 || preview.Missing[0] != 8 {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	for _, admin := range []bool{false, true} {
		m.ExpectBegin()
		m.ExpectQuery("SELECT .*purpose.* FROM .asset. WHERE .*FOR UPDATE").WillReturnRows(rows())
		m.ExpectCommit()
		if admin {
			err = AdminTrashAsset(7)
		} else {
			err = DeleteUserAsset(1, 0, 7)
		}
		if !errors.Is(err, ErrAssetProtected) {
			t.Fatalf("admin=%v err=%v", admin, err)
		}
	}
}

func TestTemporaryMediaBindingRejectsExplicitlyTrashedFiles(t *testing.T) {
	db, m := trackingDB(t)
	for _, tc := range []struct {
		source, purpose, category string
		temporary                 bool
	}{
		{"media", "", "", true}, {"media", "project", "", true}, {"media", "", "style", false},
		{"media", "auxiliary", "", false}, {"import", "project", "", false},
	} {
		p := storageProjection{UserId: 2}
		refs := bindingSet{}
		refs.put("input", 3, "", true)
		m.ExpectQuery("SELECT .*purpose.*library_category.* FROM .asset. .*FOR UPDATE").WithArgs(3).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "source", "purpose", "library_category", "deleted_at"}).
				AddRow(3, 2, tc.source, tc.purpose, tc.category, time.Now()))
		err := p.resolveFileRefs(db, "generation_task", refs, true)
		if tc.temporary && err != nil || !tc.temporary && !errors.Is(err, ErrAssetInTrash) {
			t.Fatalf("source=%+v err=%v", tc, err)
		}
	}
}

func TestImportCopyPurposeNeverCopiesSourceCategory(t *testing.T) {
	for _, tc := range []struct{ source, purpose, want string }{
		{"media", "", "project"}, {"media", "auxiliary", "auxiliary"}, {"upload", "auxiliary", "auxiliary"},
		{"import", "project", "project"}, {"import", "auxiliary", "auxiliary"}, {"upload", "", ""}, {"import", "", ""},
	} {
		src := Asset{Id: 22, UserId: 5, TeamId: 3, Source: tc.source, Purpose: tc.purpose, LibraryCategory: "style", StorageKey: "owned", Size: 99, TaskId: 55, FileId: 14, CoverFileId: 15}
		row := src.NewImportCopy(2, 0, 7)
		if row.Purpose != tc.want || row.Source != AssetSourceImport || row.LibraryCategory != "" || row.ImportFrom != 7 ||
			row.UserId != 2 || row.TeamId != 0 || row.StorageKey != "" || row.Size != 0 || row.FileId != 14 || row.CoverFileId != 15 ||
			row.TaskId != 0 || row.IsTemporaryMedia() || src.LibraryCategory != "style" || src.TeamId != 3 || src.Purpose != tc.purpose {
			t.Fatalf("copy mutated source or lost purpose: %+v -> %+v", tc, row)
		}
	}
}

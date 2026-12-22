package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// 3 种项目状态 × 4 种来源/媒体样本 × 2 种使用状态 × 2 种收录状态 × 2 种确认方式。
// 同批交错提交，用独立的预期表核对每条记录和实际文件状态，不按汇总数推断。
func TestAssetLabDeleteCombinations(t *testing.T) {
	lab := newCleanupMatrixLab(t, false)
	type sample struct {
		a                  Asset
		name               string
		trash, used, saved bool
	}
	for _, files := range []bool{false, true} {
		for _, scope := range []string{AssetSourceGenerated, AssetSourceUpload} {
			kinds := [][2]string{{AssetSourceGenerated, AssetTypeImage}, {AssetSourceCompose, AssetTypeVideo}}
			if scope == AssetSourceUpload {
				kinds = [][2]string{{AssetSourceUpload, AssetTypeVideo}, {AssetSourceUpload, AssetTypeAudio}}
			}
			var items []sample
			var ids []int
			for _, project := range []string{"unassigned", "active", "trash"} {
				p := Project{UserId: lab.user, Name: NewTaskNo()}
				if project != "unassigned" {
					lab.must(lab.tx.Create(&p).Error)
				}
				for _, kind := range kinds {
					for _, saved := range []bool{false, true} {
						for _, used := range []bool{false, true} {
							f := lab.object()
							a := Asset{UserId: lab.user, ProjectId: p.Id, Type: kind[1], Source: kind[0], Size: f.Size, StorageKey: f.StorageKey, Url: "/upload/" + f.StorageKey}
							lab.must(a.InsertTx(lab.tx))
							lab.must(lab.tx.First(&a, a.Id).Error)
							if a.FileId != f.Id {
								t.Fatal("fixture binding mismatch")
							}
							if saved {
								lab.must(SetLibraryCategoryTx(lab.tx, lab.user, 0, a.Id, "", "other", nil))
							}
							if used {
								graph := fmt.Sprintf(`{"nodes":[{"data":{"assetId":%d}}]}`, a.Id)
								lab.must(lab.tx.Create(&Canvas{UserId: lab.user, Graph: graph}).Error)
							}
							name := fmt.Sprintf("%s/%s_%s/used=%t/saved=%t/files=%t", project, kind[0], kind[1], used, saved, files)
							items = append(items, sample{a, name, project == "trash", used, saved})
							ids = append(ids, a.Id)
						}
					}
				}
				if project == "trash" {
					lab.must(TrashProject(lab.user, p.Id))
				}
			}
			req := AssetRemovalRequest{Scope: scope, IDs: ids, PurgeFiles: files}
			if files {
				req.PurgeIDs = ids
			}
			out, err := req.Apply(context.Background(), lab.user, 0, func(f StorageFile) bool { return f.Instance == "lab" })
			lab.must(err)
			for _, item := range items {
				t.Run(item.name, func(t *testing.T) {
					id := item.a.Id
					queued := files && !item.trash && !item.used && !item.saved
					if slices.Contains(out.Removed, id) == item.trash || slices.Contains(out.Missing, id) != item.trash ||
						slices.Contains(out.QueuedIDs, id) != queued || slices.Contains(out.KeptIDs, id) != (!queued && !item.trash) {
						t.Fatalf("decision for %d: %+v", id, out)
					}
					var f StorageFile
					if err := lab.tx.First(&f, item.a.FileId).Error; err != nil {
						t.Fatal(err)
					}
					var rows []Asset
					if err := lab.tx.Unscoped().Where("id=?", id).Find(&rows).Error; err != nil {
						t.Fatal(err)
					}
					if queued {
						if f.State != FilePurgePending || f.PurgeAssetId != id || len(rows) != 0 {
							t.Fatalf("retirement not atomic: state=%s rows=%d", f.State, len(rows))
						}
						return
					}
					if f.State != FileReady || len(rows) != 1 || rows[0].Url != item.a.Url || rows[0].DeletedAt.Valid ||
						(rows[0].SourceRemovedAt != 0) == item.trash || (rows[0].LibraryCategory != "") != item.saved {
						t.Fatalf("record or file changed unexpectedly: state=%s rows=%+v", f.State, rows)
					}
				})
			}
		}
	}
}

// 在 A 的生成历史中主动移除，B 和 C 里的引用先后消失。模拟时间只修改
// 本事务内临时样本的时间戳，实际执行与后台一致的复核和入队路径。
func TestAssetLabDeleteLastUse(t *testing.T) {
	l := newCleanupMatrixLab(t, true)
	ctx := context.Background()
	p := Project{UserId: l.user, Name: "A"}
	l.must(l.tx.Create(&p).Error)
	a := l.asset(l.object(), AssetSourceGenerated, p.Id, nil)
	bind := func(name string) Canvas {
		other := Project{UserId: l.user, Name: name}
		l.must(l.tx.Create(&other).Error)
		c := Canvas{UserId: l.user, ProjectId: other.Id, Graph: fmt.Sprintf(`{"nodes":[{"data":{"assetId":%d}}]}`, a.Id)}
		l.must(l.tx.Create(&c).Error)
		return c
	}
	b, c := bind("B"), bind("C")
	if res := l.remove(AssetSourceGenerated, a.Id); !slices.Equal(res.KeptIDs, []int{a.Id}) {
		t.Fatal("still in use", res)
	}
	older := time.Now().Unix() - 60*daySeconds
	l.must(l.tx.Model(&Asset{}).Where("id=?", a.Id).Updates(map[string]any{"source_removed_at": older, "recycle_after": older + 30*daySeconds}).Error)
	verify := func(stage string, allow bool) {
		t.Helper()
		res, err := purgeAssets(ctx, l.user, 0, []int{a.Id}, purgeRemovedSource, func(f StorageFile) bool { return f.Id == a.FileId })
		l.must(err)
		if allow {
			if !slices.Equal(res.PendingFileIDs, []int{a.FileId}) {
				t.Fatal(stage, res)
			}
			l.state(a.FileId, FilePurgePending)
		} else {
			if len(res.PendingFileIDs) != 0 || !slices.Equal(res.Protected, []int{a.Id}) {
				t.Fatal(stage, res)
			}
			l.state(a.FileId, FileReady)
		}
		t.Log(stage)
	}
	unbind := func(c Canvas) { l.must(l.tx.Model(&c).Update("graph", EmptyCanvasGraph).Error) }
	age := func() {
		l.must(l.tx.Exec("UPDATE storage_file_ref SET updated_at=? WHERE asset_id=? AND owner_type='canvas' AND active=0", older, a.Id).Error)
		l.must(l.tx.Exec("UPDATE asset SET last_unreferenced_at=? WHERE id=?", older, a.Id).Error)
	}
	verify("two references after original deadline", false)
	unbind(b)
	age()
	verify("one remaining reference", false)
	unbind(c)
	verify("grace restarts after last use", false)
	age()
	d := bind("D")
	verify("new use before collection", false)
	unbind(d)
	verify("grace restarted again", false)
	age()
	verify("explicit removal after all grace periods", true)
}

func TestAssetLabDeletePaging(t *testing.T) {
	l := newCleanupMatrixLab(t, false)
	ctx := context.Background()
	last := l.asset(l.object(), AssetSourceUpload, 0, nil)
	var protected []int
	var nodes []string
	for range AssetRemovalLimit {
		a := l.asset(l.object(), AssetSourceGenerated, 0, nil)
		protected = append(protected, a.Id)
		nodes = append(nodes, fmt.Sprintf(`{"data":{"assetId":%d}}`, a.Id))
	}
	l.must(l.tx.Create(&Canvas{UserId: l.user, Graph: `{"nodes":[` + strings.Join(nodes, ",") + `]}`}).Error)
	filters := AssetCleanupFilters{"unassigned", "archived", "unused"}
	first, err := PreviewAssetCleanup(ctx, l.user, 0, filters, 0)
	l.must(err)
	if len(first.Items) != 0 || first.NextBeforeID != protected[0] {
		t.Fatalf("protected page lost its cursor: %+v", first)
	}
	next, err := PreviewAssetCleanup(ctx, l.user, 0, filters, first.NextBeforeID)
	l.must(err)
	if len(next.Items) != 1 || next.Items[0].Id != last.Id || next.NextBeforeID != 0 {
		t.Fatalf("last page: %+v", next)
	}
	res, err := ConfirmAssetCleanupWithFiles(ctx, l.user, 0, filters, protected, func(StorageFile) bool { return true })
	l.must(err)
	if !slices.Equal(res.Missing, protected) || len(res.Removed) > 0 || len(res.PendingFileIDs) > 0 {
		t.Fatal("protected page not skipped", res)
	}
	mixed := append(slices.Clone(protected[1:]), last.Id)
	res, err = ConfirmAssetCleanupWithFiles(ctx, l.user, 0, filters, mixed, func(StorageFile) bool { return true })
	l.must(err)
	if !slices.Equal(res.Missing, protected[1:]) || !slices.Equal(res.QueuedIDs, []int{last.Id}) {
		t.Fatal("wrong 100-row batch", res)
	}
}

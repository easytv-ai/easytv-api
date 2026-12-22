package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"gorm.io/gorm"
)

// 仅通过 labDB 连接隔离库。回滚包含清理队列在内的所有写入，消费只调用测试替身。
type cleanupMatrixLab struct {
	t      *testing.T
	tx     *gorm.DB
	user   int
	policy RetentionPolicy
}

func newCleanupMatrixLab(t *testing.T, enabled bool) *cleanupMatrixLab {
	t.Helper()
	tx := labDB(t).Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	prior := currentRetention.Load()
	t.Cleanup(func() { currentRetention.Store(prior); tx.Rollback() })
	DB = tx
	lab := &cleanupMatrixLab{t: t, tx: tx, policy: DefaultRetentionPolicy()}
	user := User{Username: NewTaskNo(), Status: 1}
	lab.must(tx.Create(&user).Error)
	lab.user = user.Id
	p, err := readPolicy(tx)
	lab.must(err)
	lab.policy.Revision = p.Revision + 1
	lab.policy.Enabled = enabled
	lab.must(tx.Create(&lab.policy).Error)
	currentRetention.Store(&lab.policy)
	return lab
}

func (lab *cleanupMatrixLab) must(err error) {
	lab.t.Helper()
	if err != nil {
		lab.t.Fatal(err)
	}
}

func (lab *cleanupMatrixLab) object() StorageFile {
	lab.t.Helper()
	key := "matrix-" + NewTaskNo()
	f, err := BeginStorageFile(lab.tx, "local", "lab", "", key)
	lab.must(err)
	lab.must(FinishStorageFile(lab.tx, f.Id, "/upload/"+key, digest(key), int64(len(key)), true))
	return lab.state(f.Id, FileReady)
}

func (lab *cleanupMatrixLab) state(id int, state string) StorageFile {
	lab.t.Helper()
	var f StorageFile
	lab.must(lab.tx.First(&f, id).Error)
	if f.State != state {
		lab.t.Fatalf("file #%d got %q (%s), want %q", id, f.State, f.PurgeReason, state)
	}
	return f
}

func (lab *cleanupMatrixLab) asset(f StorageFile, source string, projectID int, cover *StorageFile) Asset {
	lab.t.Helper()
	a := Asset{UserId: lab.user, ProjectId: projectID, Type: "image", Source: source, Size: f.Size, StorageKey: f.StorageKey, Url: "/upload/" + f.StorageKey}
	if cover != nil {
		a.Type = "video"
		a.CoverUrl = "/upload/" + cover.StorageKey
	}
	lab.must(a.InsertTx(lab.tx))
	var row Asset
	lab.must(lab.tx.First(&row, a.Id).Error)
	if row.FileId != f.Id || (cover != nil && row.CoverFileId != cover.Id) {
		lab.t.Fatal("missing fixture binding")
	}
	return row
}

func (lab *cleanupMatrixLab) remove(scope string, ids ...int) *AssetRemoval {
	lab.t.Helper()
	req := AssetRemovalRequest{Scope: scope, IDs: ids, PurgeFiles: true, PurgeIDs: ids}
	result, err := req.Apply(context.Background(), lab.user, 0, func(f StorageFile) bool { return f.Instance == "lab" })
	lab.must(err)
	if !slices.Equal(result.Removed, ids) || len(result.Missing) != 0 {
		lab.t.Fatalf("unexpected removal %+v", result)
	}
	return result
}

// 关闭自动过期不撤销手动移除。重新启用后已过期记录也必须等完整提醒期。
func TestAssetLabCleanupDeleteMatrixPolicy(t *testing.T) {
	lab := newCleanupMatrixLab(t, false)
	now := time.Now().Unix()
	p := Project{UserId: lab.user, Name: "matrix project"}
	lab.must(lab.tx.Create(&p).Error)
	manual := lab.asset(lab.object(), AssetSourceGenerated, 0, nil)
	task := GenerationTask{TaskNo: NewTaskNo(), UserId: lab.user, Status: TaskStatusSucceeded, ResultAssetId: manual.Id, ResultUrl: manual.Url, CostPoints: 7, Type: "image"}
	lab.must(lab.tx.Create(&task).Error)
	expired := lab.asset(lab.object(), AssetSourceUpload, 0, nil)
	trashed := lab.asset(lab.object(), AssetSourceUpload, p.Id, nil)
	oldExpired := lab.asset(lab.object(), AssetSourceUpload, p.Id, nil)
	recent := lab.asset(lab.object(), AssetSourceUpload, 0, nil)
	// 旧版无版本号的手动移除和旧策略自动过期有不同的授权依据。
	for _, a := range []Asset{manual, expired, trashed, oldExpired, recent} {
		fields := map[string]any{"source_removed_at": now - 45*daySeconds, "source_remove_reason": "manual", "recycle_after": now - 1}
		if a.Id == expired.Id || a.Id == oldExpired.Id {
			fields["source_remove_reason"] = "expired"
		}
		if a.Id == manual.Id {
			fields["retention_policy"] = 0
			fields["source_expires_at"] = 0
		}
		if a.Id == recent.Id {
			fields["last_unreferenced_at"] = now
		}
		lab.must(lab.tx.Model(&Asset{}).Where("id=?", a.Id).Updates(fields).Error)
	}
	lab.must(TrashProject(lab.user, p.Id))
	purge := func(ids ...int) *AssetPurgeResult {
		t.Helper()
		result, err := purgeAssets(context.Background(), lab.user, 0, ids, purgeRemovedSource, func(f StorageFile) bool { return f.Instance == "lab" })
		lab.must(err)
		return result
	}
	off := purge(manual.Id, expired.Id, trashed.Id, oldExpired.Id, recent.Id)
	if !slices.Equal(off.OriginalQueued, []int{manual.Id}) || !slices.Equal(off.Protected, []int{expired.Id, recent.Id}) || !slices.Equal(off.Missing, []int{trashed.Id, oldExpired.Id}) {
		t.Fatalf("paused policy or project not respected: %+v", off)
	}
	var retired GenerationTask
	lab.must(lab.tx.First(&retired, task.Id).Error)
	if !retired.ResultExpired || retired.ResultAssetId != 0 || retired.ResultUrl != "" || retired.CostPoints != 7 || retired.Status != TaskStatusSucceeded {
		t.Fatal("legacy task result not retired safely")
	}
	reenable := lab.policy
	reenable.Enabled = true
	active, err := SaveRetentionPolicy(reenable, lab.user)
	lab.must(err)
	if active.AutomaticDue(now) {
		t.Fatal("notice missing")
	}
	lab.must(RestoreProject(lab.user, p.Id))
	notice := purge(expired.Id, trashed.Id, oldExpired.Id)
	if !slices.Equal(notice.OriginalQueued, []int{trashed.Id}) || !slices.Equal(notice.Protected, []int{expired.Id}) || !slices.Equal(notice.Missing, []int{oldExpired.Id}) {
		t.Fatalf("notice or restored project not respected: %+v", notice)
	}
	active.Revision++
	active.AutoAfter = now - 1
	lab.must(lab.tx.Create(&active).Error)
	currentRetention.Store(&active)
	due := purge(expired.Id, oldExpired.Id, recent.Id)
	if !slices.Equal(due.OriginalQueued, []int{expired.Id}) || !slices.Equal(due.Missing, []int{oldExpired.Id}) || !slices.Equal(due.Protected, []int{recent.Id}) {
		t.Fatalf("automatic expiry after notice: %+v", due)
	}
	lab.state(oldExpired.FileId, FileReady)
	lab.state(recent.FileId, FileReady)
}

// 同一个原件可关联多个资产。封面单独排队不能把原件计为已清理。
func TestAssetLabCleanupDeleteMatrixCoverOnly(t *testing.T) {
	lab := newCleanupMatrixLab(t, false)
	f, cover := lab.object(), lab.object()
	first := lab.asset(f, AssetSourceUpload, 0, &cover)
	second := lab.asset(f, AssetSourceUpload, 0, nil)
	result := lab.remove(AssetSourceUpload, first.Id)
	if len(result.QueuedIDs) != 0 || !slices.Equal(result.KeptIDs, []int{first.Id}) || !slices.Equal(result.PendingFileIDs, []int{cover.Id}) {
		t.Fatalf("cover counted as original: %+v", result)
	}
	if saved := lab.state(f.Id, FileReady); saved.PurgeReason != "referenced" || saved.PurgeAssetId != first.Id {
		t.Fatal("shared receipt lost")
	}
	if queued := lab.state(cover.Id, FilePurgePending); queued.PurgeSlot != "cover" {
		t.Fatal("cover receipt lost")
	}
	result = lab.remove(AssetSourceUpload, second.Id)
	if !slices.Equal(result.QueuedIDs, []int{second.Id}) || !slices.Equal(result.PendingFileIDs, []int{f.Id}) {
		t.Fatalf("last copy: %+v", result)
	}
	if queued := lab.state(f.Id, FilePurgePending); queued.PurgeAssetId != second.Id || queued.PurgeSlot != "original" {
		t.Fatal("last binding did not replace prior receipt")
	}
}

func TestAssetLabCleanupDeleteMatrixSharedBatch(t *testing.T) {
	lab := newCleanupMatrixLab(t, true)
	ctx := context.Background()
	f := lab.object()
	a := lab.asset(f, AssetSourceUpload, 0, nil)
	b := lab.asset(f, AssetSourceUpload, 0, nil)
	result := lab.remove(AssetSourceUpload, a.Id, b.Id)
	if !slices.Equal(result.QueuedIDs, []int{a.Id, b.Id}) || !slices.Equal(result.PendingFileIDs, []int{f.Id}) {
		t.Fatalf("shared batch counted twice: %+v", result)
	}
	pending := lab.state(f.Id, FilePurgePending)
	if pending.PurgeAssetId != a.Id || pending.PurgeSlot != "original" {
		t.Fatal("no exact retired binding")
	}
	// 模拟旧客户端写入的 URL，未经过新版引用投影。
	cv := Canvas{UserId: lab.user, Graph: "{}"}
	lab.must(lab.tx.Create(&cv).Error)
	lab.must(lab.tx.Exec("UPDATE canvas SET thumbnail_url=? WHERE id=?", a.Url, cv.Id).Error)
	attempt := func(want int) {
		t.Helper()
		calls := 0
		n, held, err := CollectPendingFiles(ctx, func(_ context.Context, current StorageFile) error {
			calls++
			if current.Id != f.Id {
				t.Fatal("unrelated file")
			}
			return nil
		}, result.PendingFileIDs)
		lab.must(err)
		if n != want || calls != want || held != 0 {
			t.Fatalf("calls=%d purged=%d held=%d want=%d", calls, n, held, want)
		}
	}
	attempt(0)
	if kept := lab.state(f.Id, FileReady); kept.PurgeReason != "referenced" {
		t.Fatal("late historical URL ignored")
	}
	lab.must(lab.tx.Exec("UPDATE canvas SET thumbnail_url='' WHERE id=?", cv.Id).Error)
	old := time.Now().Unix() - 45*daySeconds
	lab.must(lab.tx.Exec("UPDATE storage_file SET updated_at=? WHERE id=?", old, f.Id).Error)
	recheck := func() {
		t.Helper()
		_, err := RecheckRetainedFiles(ctx, f.Id-1, lab.policy, func(current StorageFile) bool { return current.Id == f.Id })
		lab.must(err)
	}
	recheck()
	lab.state(f.Id, FileReady)
	lab.must(lab.tx.Exec("UPDATE storage_file_ref SET updated_at=? WHERE file_id=? AND owner_type='asset' AND owner_id IN ? AND active=0", old, f.Id, []int{a.Id, b.Id}).Error)
	recheck()
	lab.state(f.Id, FilePurgePending)
	attempt(1)
	lab.state(f.Id, FilePurged)
	attempt(0)
}

func TestAssetLabCleanupDeleteMatrixRetry(t *testing.T) {
	lab := newCleanupMatrixLab(t, false)
	ctx := context.Background()
	f := lab.object()
	a := lab.asset(f, AssetSourceGenerated, 0, nil)
	task := GenerationTask{TaskNo: NewTaskNo(), UserId: lab.user, Status: TaskStatusSucceeded, ResultAssetId: a.Id, ResultUrl: a.Url, CostPoints: 7, Type: "image"}
	lab.must(lab.tx.Create(&task).Error)
	removed := lab.remove(AssetSourceGenerated, a.Id)
	done, held, err := CollectPendingFiles(ctx, func(context.Context, StorageFile) error { return CheckRead }, removed.PendingFileIDs)
	lab.must(err)
	if done != 0 || held != 1 {
		t.Fatalf("unexpected failure counts: %d,%d", done, held)
	}
	row := lab.state(f.Id, FilePurgeHold)
	if row.PurgeReason != "read_failed" {
		t.Fatalf("wrong hold: %s", row.PurgeReason)
	}
	exact := StorageRetryRequest{Status: FilePurgeHold, ID: f.Id, OccurredAt: row.UpdatedAt, Reason: row.PurgeReason}
	stale := exact
	stale.OccurredAt--
	queued, err := QueueStorageRetries(ctx, []StorageRetryRequest{stale, exact, exact})
	lab.must(err)
	if queued.Queued != 1 || queued.Skipped != 2 {
		t.Fatalf("retry deduplication: %+v", queued)
	}
	snap := lab.state(f.Id, FilePurgeHold)
	if snap.StorageRetryAt <= 0 {
		t.Fatal("retry not persisted")
	}
	verified := 0
	lab.must(retryHeldFile(ctx, snap, func(_ context.Context, current StorageFile) error {
		verified++
		if current != snap {
			t.Fatal("wrong file verified")
		}
		return nil
	}))
	lab.state(f.Id, FilePurgePending)
	// 刚退役的任务结果不能被当作新增引用。真正执行消费时仍需重查。
	done, held, err = CollectPendingFiles(ctx, func(_ context.Context, current StorageFile) error {
		if current.Id != f.Id {
			t.Fatal("unexpected object")
		}
		return nil
	}, removed.PendingFileIDs)
	lab.must(err)
	if done != 1 || held != 0 || verified != 1 {
		t.Fatalf("unexpected recovery: %d,%d,%d", done, held, verified)
	}
	lab.state(f.Id, FilePurged)
	staleResult, err := QueueStorageRetries(ctx, []StorageRetryRequest{exact})
	lab.must(err)
	if staleResult.Queued != 0 || staleResult.Skipped != 1 {
		t.Fatal("accepted stale retry after purge")
	}
}

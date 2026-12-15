package service

import (
	"errors"
	"io"
	"testing"
	"time"

	"easytv-api/model"
)

// flakyStorage 前 failures 次删除都失败，之后成功。
type flakyStorage struct {
	failures int
	removed  []string
}

func (s *flakyStorage) Save(string, io.Reader) (string, error) { return "", nil }
func (s *flakyStorage) Remove(key string) error {
	if s.failures > 0 {
		s.failures--
		return errors.New("oss timeout")
	}
	s.removed = append(s.removed, key)
	return nil
}

// memGarbage 内存里的账本。
type memGarbage struct {
	rows       map[int]*model.StorageGarbage
	next       int
	referenced map[string]bool
}

func newMemGarbage() *memGarbage {
	return &memGarbage{rows: map[int]*model.StorageGarbage{}, referenced: map[string]bool{}}
}

func (m *memGarbage) Add(key, reason string, nextAt int64) error {
	for _, row := range m.rows {
		if row.StorageKey == key {
			return nil
		}
	}
	m.next++
	m.rows[m.next] = &model.StorageGarbage{Id: m.next, StorageKey: key, LastError: reason, NextAt: nextAt}
	return nil
}

func (m *memGarbage) Due(now int64, limit int) ([]*model.StorageGarbage, error) {
	var list []*model.StorageGarbage
	for _, row := range m.rows {
		if row.NextAt > 0 && row.NextAt <= now && len(list) < limit {
			copyRow := *row
			list = append(list, &copyRow)
		}
	}
	return list, nil
}

func (m *memGarbage) Done(id int) error { delete(m.rows, id); return nil }

func (m *memGarbage) Defer(id, attempts int, reason string, nextAt int64) error {
	row := m.rows[id]
	row.Attempts, row.LastError, row.NextAt = attempts, reason, nextAt
	return nil
}

func (m *memGarbage) Referenced(key string) bool { return m.referenced[key] }

func swapGarbage(t *testing.T, storage Storage) *memGarbage {
	t.Helper()
	oldStorage, oldStore := DefaultStorage, storageGarbage
	mem := newMemGarbage()
	DefaultStorage, storageGarbage = storage, mem
	t.Cleanup(func() { DefaultStorage, storageGarbage = oldStorage, oldStore })
	return mem
}

// 让账本里的记录全部到期，省得测试里真的等
func (m *memGarbage) makeDue() {
	for _, row := range m.rows {
		if row.NextAt > 0 {
			row.NextAt = time.Now().Unix() - 1
		}
	}
}

// 删成功不记账；删失败记一行，到期后重试，删成才销账。
func TestRemoveStoredQueuesFailureAndSweepRetries(t *testing.T) {
	storage := &flakyStorage{}
	mem := swapGarbage(t, storage)

	if !RemoveStored("2026/12/13/ok.png") || len(mem.rows) != 0 {
		t.Fatal("删成功不该记账")
	}

	storage.failures = 2
	if RemoveStored("2026/12/13/a.mp4") {
		t.Fatal("这次应该删失败")
	}
	if len(mem.rows) != 1 {
		t.Fatalf("删失败应记一行，得到 %d", len(mem.rows))
	}
	// 还没到期：不动它
	if removed, failed := RunStorageGarbageSweep(); removed != 0 || failed != 0 {
		t.Fatalf("没到期不该重试，得到 removed=%d failed=%d", removed, failed)
	}

	mem.makeDue()
	if removed, failed := RunStorageGarbageSweep(); removed != 0 || failed != 1 {
		t.Fatalf("第一次重试应仍失败，得到 removed=%d failed=%d", removed, failed)
	}
	row := mem.rows[1]
	if row.Attempts != 1 || row.NextAt <= time.Now().Unix() {
		t.Fatalf("失败后应记次数并推后，得到 %+v", row)
	}

	mem.makeDue()
	if removed, failed := RunStorageGarbageSweep(); removed != 1 || failed != 0 {
		t.Fatalf("第二次重试应删成，得到 removed=%d failed=%d", removed, failed)
	}
	if len(mem.rows) != 0 {
		t.Fatal("删成之后应销账")
	}
	if got := storage.removed; len(got) != 2 || got[1] != "2026/12/13/a.mp4" {
		t.Fatalf("存储里删掉的不对：%v", got)
	}
}

// 记账之后 key 又被资产行用上：不删文件，直接销账。
func TestSweepSkipsKeyReferencedAgain(t *testing.T) {
	storage := &flakyStorage{failures: 1}
	mem := swapGarbage(t, storage)
	RemoveStored("2026/12/13/b.png")
	mem.referenced["2026/12/13/b.png"] = true
	mem.makeDue()
	if removed, failed := RunStorageGarbageSweep(); removed != 0 || failed != 0 {
		t.Fatalf("被引用的 key 不该去删，得到 removed=%d failed=%d", removed, failed)
	}
	if len(mem.rows) != 0 || len(storage.removed) != 0 {
		t.Fatalf("应销账且不删文件，rows=%d removed=%v", len(mem.rows), storage.removed)
	}
}

// 一直删不掉：间隔翻倍、封顶一天，试满次数后停下来留给人工。
func TestSweepBacksOffAndGivesUp(t *testing.T) {
	if storageGarbageDelay(1) != 10*time.Minute || storageGarbageDelay(2) != 20*time.Minute {
		t.Fatalf("前两次间隔不对：%v %v", storageGarbageDelay(1), storageGarbageDelay(2))
	}
	if storageGarbageDelay(30) != 24*time.Hour {
		t.Fatalf("间隔应封顶一天，得到 %v", storageGarbageDelay(30))
	}
	storage := &flakyStorage{failures: 1000}
	mem := swapGarbage(t, storage)
	RemoveStored("2026/12/13/c.mp4")
	for i := 0; i < storageGarbageMaxTries+5; i++ {
		mem.makeDue()
		RunStorageGarbageSweep()
	}
	row := mem.rows[1]
	if row == nil || row.Attempts != storageGarbageMaxTries || row.NextAt != 0 {
		t.Fatalf("试满 %d 次后应停下并保留记录，得到 %+v", storageGarbageMaxTries, row)
	}
}

// 空 key、没有存储：什么都不做。
func TestRemoveStoredIgnoresEmpty(t *testing.T) {
	mem := swapGarbage(t, &flakyStorage{failures: 1})
	if RemoveStored("") || len(mem.rows) != 0 {
		t.Fatal("空 key 不该有动作")
	}
	DefaultStorage = nil
	if RemoveStored("x.png") || len(mem.rows) != 0 {
		t.Fatal("没有存储时不该有动作")
	}
}

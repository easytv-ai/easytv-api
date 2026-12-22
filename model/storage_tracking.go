package model

import (
	"errors"
	"reflect"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Register on API and worker DBs after schema setup. The projection runs in
// the business transaction (including map updates and soft deletes). No
// startup scan and no attempt to infer historical ownership.
const storageCallback = "easytv:storage_binding"
const capturedKey = "easytv:storage_owner_ids"
const priorAssetKey = "easytv:legacy_asset_ids"

func StorageTrackingEnabled(tx *gorm.DB) bool {
	return tx != nil && tx.Callback().Create().Get(storageCallback) != nil
}

func RegisterStorageTracking(db *gorm.DB) error {
	if StorageTrackingEnabled(db) {
		return nil
	}
	if db.SkipDefaultTransaction {
		return errors.New("storage tracking requires transactions")
	}
	if err := db.Callback().Create().After("gorm:create").Before("gorm:after_create").Register(storageCallback, storageCreated); err != nil {
		return err
	}
	if err := db.Callback().Update().Before("gorm:update").Register(storageCallback+":capture", captureStorageOwners); err != nil {
		return err
	}
	if err := db.Callback().Delete().Before("gorm:delete").Register(storageCallback+":capture", captureRemovedOwners); err != nil {
		return err
	}
	if err := db.Callback().Update().After("gorm:update").Before("gorm:after_update").Register(storageCallback, storageChanged("update")); err != nil {
		return err
	}
	return db.Callback().Delete().After("gorm:delete").Before("gorm:after_delete").Register(storageCallback, storageChanged("delete"))
}

var ErrPublishedCanvas = errors.New("公开作品仍依赖该画布，请先关闭作品的制作过程和做同款，或下架作品")
var ErrAssetInTrash = errors.New("引用素材已不可用，请重新选择")

// Project trash cascades to canvases in the same transaction. Lock the
// matching work until commit, including when an admin initiated the delete.
func captureRemovedOwners(tx *gorm.DB) {
	captureStorageOwners(tx)
	if !tracksOwner(tx) || tx.Statement.Table != "canvas" {
		return
	}
	value, ok := tx.Statement.Settings.Load(capturedKey)
	if !ok || len(value.([]int)) == 0 {
		return
	}
	ids := value.([]int)
	var works []Work
	err := storageSession(tx).Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").
		Where("status = ? AND COALESCE(snapshot_id,0) = 0 AND (((show_process = ? OR open_source = 1) AND canvas_id IN ?) OR (open_source = 1 AND source_canvas_id IN ?))", WorkStatusPublished, true, ids, ids).
		Limit(1).Find(&works).Error
	if err != nil {
		tx.AddError(err)
	} else if len(works) > 0 {
		tx.AddError(ErrPublishedCanvas)
	}
}

func storageSession(tx *gorm.DB) *gorm.DB {
	return tx.Session(&gorm.Session{NewDB: true, SkipHooks: true})
}

func tracksOwner(tx *gorm.DB) bool {
	return tx.Error == nil && !tx.DryRun && !tx.Statement.SkipHooks && tx.Statement.Schema != nil && storageFields[tx.Statement.Table] != ""
}

func storageCreated(tx *gorm.DB) {
	if !tracksOwner(tx) || tx.RowsAffected == 0 {
		return
	}
	pk := tx.Statement.Schema.LookUpField("id")
	if pk == nil {
		return
	}
	value := tx.Statement.ReflectValue
	var ids []int
	add := func(v reflect.Value) {
		id, _ := pk.ValueOf(tx.Statement.Context, reflect.Indirect(v))
		if n, ok := id.(int); ok && n > 0 {
			ids = append(ids, n)
		}
	}
	switch value.Kind() {
	case reflect.Struct:
		add(value)
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			add(value.Index(i))
		}
	default:
		tx.AddError(errors.New("unsupported media record creation"))
		return
	}
	if len(ids) == 0 {
		tx.AddError(errors.New("missing media record identity"))
		return
	}
	tx.AddError(syncStorageOwners(storageSession(tx), tx.Statement.Table, ids, "create", nil))
}

// Optimistic updates change version/status, so the original WHERE is no
// longer valid after the write. Capture IDs first using the same predicates.
func captureStorageOwners(tx *gorm.DB) {
	if !tracksOwner(tx) {
		return
	}
	tx.Statement.Settings.Delete(capturedKey)
	tx.Statement.Settings.Delete(priorAssetKey)
	if fields, ok := tx.Statement.Dest.(map[string]any); ok {
		watched := " " + storageFields[tx.Statement.Table] + " "
		relevant := false
		for name := range fields {
			if strings.Contains(watched, " "+name+" ") {
				relevant = true
				break
			}
		}
		if !relevant {
			return
		}
	}
	q := storageSession(tx).Model(tx.Statement.Model)
	if tx.Statement.Unscoped {
		q = q.Unscoped()
	}
	where, ok := tx.Statement.Clauses["WHERE"]
	if ok {
		q = q.Clauses(where.Expression)
	}
	var explicit int
	if pk := tx.Statement.Schema.LookUpField("id"); pk != nil {
		v := reflect.Indirect(reflect.ValueOf(tx.Statement.Model))
		if v.Kind() == reflect.Struct {
			id, _ := pk.ValueOf(tx.Statement.Context, v)
			explicit, _ = id.(int)
		}
	}
	if explicit != 0 {
		q = q.Where("id = ?", explicit)
	} else if !ok {
		return
	}
	q = q.Clauses(clause.Locking{Strength: "UPDATE"}).Order("id")
	var ids []int
	table := tx.Statement.Table
	if docs := coverageFields(table); len(docs) > 0 {
		// 首次编辑旧文档时区分原有跨作者引用与本次新填的 ID。复用已有的行锁，
		// 有完整覆盖的正常更新不传回大字段。表名和字段均来自固定白名单。
		cols := []string{"id"}
		covered := "EXISTS (SELECT 1 FROM storage_coverage sc WHERE sc.owner_type = '" + table + "' AND sc.owner_id = " + table + ".id AND sc.fingerprint <> ''"
		if table == "canvas" || table == "canvas_timeline" {
			// 旧版可能为无效 ID 写入了空槽。只有旧文档实际还含该编号时，
			// 才允许保留它，不能凭空槽重新引入已退役的素材。
			covered += " AND NOT EXISTS (SELECT 1 FROM storage_file_ref r WHERE r.owner_type=sc.owner_type AND r.owner_id=sc.owner_id AND r.active=0 AND r.asset_id=0 AND r.slot LIKE 'asset.%')"
		}
		for _, col := range docs {
			cols = append(cols, "IF("+covered+"), NULL, "+col+") AS "+col)
		}
		var previous []storageProjection
		if err := q.Select(strings.Join(cols, ", ")).Find(&previous).Error; err != nil {
			tx.AddError(err)
			return
		}
		prior := make(map[int]map[int]bool)
		for i := range previous {
			old := &previous[i]
			ids = append(ids, old.Id)
			bindings, _ := old.bindings(table)
			for _, ref := range bindings {
				if !ref.RequiresAsset {
					continue
				}
				if prior[old.Id] == nil {
					prior[old.Id] = make(map[int]bool)
				}
				prior[old.Id][ref.AssetId] = true
			}
		}
		tx.Statement.Settings.Store(priorAssetKey, prior)
	} else if err := q.Pluck("id", &ids).Error; err != nil {
		tx.AddError(err)
		return
	}
	tx.Statement.Settings.Store(capturedKey, ids)
}

func storageChanged(action string) func(*gorm.DB) {
	return func(tx *gorm.DB) {
		if !tracksOwner(tx) || tx.RowsAffected == 0 {
			return
		}
		entries, ok := tx.Statement.Settings.LoadAndDelete(capturedKey)
		if !ok {
			return
		}
		ids := entries.([]int)
		if len(ids) == 0 {
			tx.AddError(errors.New("media owner changed during write"))
			return
		}
		prior, _ := tx.Statement.Settings.LoadAndDelete(priorAssetKey)
		previous, _ := prior.(map[int]map[int]bool)
		tx.AddError(syncStorageOwners(storageSession(tx), tx.Statement.Table, ids, action, previous))
	}
}

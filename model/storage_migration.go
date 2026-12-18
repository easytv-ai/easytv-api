package model

import (
	"errors"
	"sort"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ReconcileStorageReferences walks persisted owners in primary key order. Do not
// trust a client supplied asset id or create new permissions during a replay.
// Only the verified file registration phase may set asset.file_id or import grants.
func ReconcileStorageReferences(db *gorm.DB, apply bool, start string, firstID int, progress func(string, int)) error {
	if firstID < 0 || start == "asset" || (start != "" && storageFields[start] == "") || (start == "" && firstID != 0) {
		return errors.New("invalid resume position")
	}
	var tables []string
	for t := range storageFields {
		if t != "asset" {
			tables = append(tables, t)
		}
	}
	sort.Strings(tables)
	for _, t := range tables {
		if t < start {
			continue
		}
		var ids []int
		q := db.Table(t)
		if t == start && firstID > 0 {
			q = q.Where("id >= ?", firstID)
		}
		if err := q.Order("id").Pluck("id", &ids).Error; err != nil {
			return err
		}
		if apply {
			batchSize := 25
			if t == "canvas_version" || t == "canvas" {
				// Avoid holding many hot asset locks while resolving large graphs.
				batchSize = 5
			}
			for i := 0; i < len(ids); i += batchSize {
				group := ids[i:min(i+batchSize, len(ids))]
				if err := db.Transaction(func(tx *gorm.DB) error { return reconcileProjectionBatch(storageSession(tx), t, group) }); err != nil {
					progress("retry "+t+" from id", group[0])
					return err
				}
			}
		}
		progress(t, len(ids))
	}
	return nil
}

func reconcileProjectionBatch(tx *gorm.DB, table string, ids []int) error {
	var owners []storageProjection
	cols := append([]string{"id"}, strings.Fields(storageFields[table])...)
	lock := clause.Locking{Strength: "UPDATE"}
	// The shared projection has DeletedAt even for tables without that column.
	// Include recoverable trash and let bindings() decide which owners retain refs.
	if err := tx.Unscoped().Table(table).Select(cols).Clauses(lock).Where("id IN ?", ids).Order("id").Find(&owners).Error; err != nil {
		return err
	}
	var previous []StorageFileRef
	if err := tx.Clauses(lock).Where("owner_type=? AND owner_id IN ?", table, ids).Find(&previous).Error; err != nil {
		return err
	}
	old := make(map[int]bindingSet)
	for _, r := range previous {
		if old[r.OwnerId] == nil {
			old[r.OwnerId] = bindingSet{}
		}
		old[r.OwnerId][r.Slot] = r
	}
	var patches []StorageFileRef
	var changes []StorageChange
	var coverage []StorageCoverage
	for i := range owners {
		p := &owners[i]
		refs, partial := p.bindings(table)
		// Legacy foreign IDs are retained as dependencies only, never as file grants.
		p.priorAssets = map[int]bool{}
		for _, r := range refs {
			if r.AssetId > 0 {
				p.priorAssets[r.AssetId] = true
			}
		}
		for slot, r := range refs {
			before, ok := old[p.Id][slot]
			if !ok {
				continue
			}
			if !before.Active || before.AssetId != r.AssetId || before.URLHash != r.URLHash || before.RequiresAsset != r.RequiresAsset {
				partial = true
				delete(refs, slot)
			} else if before.FileId > 0 {
				delete(refs, slot)
			}
		}
		if err := p.resolveFileRefs(tx, table, refs, false); err != nil {
			if !errors.Is(err, ErrAssetInTrash) {
				return err
			}
			// A pre-existing trashed input must not be revived to complete an index.
			partial = true
			refs = nil
		}
		start := len(patches)
		for slot, r := range refs {
			if !r.Active {
				partial = true
				continue
			}
			if _, ok := old[p.Id][slot]; ok && r.FileId == 0 {
				continue
			}
			r.OwnerType = table
			r.OwnerId = p.Id
			patches = append(patches, r)
		}
		if len(patches) > start {
			changes = append(changes, StorageChange{OwnerType: table, OwnerId: p.Id, Action: "reconcile"})
		}
		if len(coverageFields(table)) > 0 {
			coverage = append(coverage, StorageCoverage{OwnerType: table, OwnerId: p.Id, Fingerprint: coverageFingerprint(table, p, partial)})
		}
	}
	if len(patches) > 0 {
		if err := tx.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"file_id", "updated_at"})}).CreateInBatches(&patches, 200).Error; err != nil {
			return err
		}
		if err := tx.Create(&changes).Error; err != nil {
			return err
		}
	}
	if len(coverage) > 0 {
		return tx.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"fingerprint"})}).Create(&coverage).Error
	}
	return nil
}

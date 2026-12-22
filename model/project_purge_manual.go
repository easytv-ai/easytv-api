package model

import (
	"context"
	"errors"
	"slices"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

type ProjectPurgePlan struct {
	Total       int    `json:"total"`
	Library     int    `json:"library"`
	InUse       int    `json:"in_use"`
	Unused      int    `json:"unused"`
	FilesPaused bool   `json:"files_paused"`
	Canvases    int    `json:"canvases"`
	Revision    string `json:"revision"`
	Blocked     bool   `json:"blocked"`
	Screenplays int    `json:"screenplays"`
	ReasonCode  string `json:"reason_code,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type manualProjectPurge struct {
	preview      bool
	revision     string
	removeUnused bool
	canRemove    func(StorageFile) bool
	confirmed    []int
	pending      []int
	policy       RetentionPolicy
	plan         ProjectPurgePlan
}

type projectBlock string

func (b projectBlock) Error() string { return ErrProjectPurgeBlocked.Error() }
func (b projectBlock) Unwrap() error { return ErrProjectPurgeBlocked }

// ProjectBlockPlan 只对可解释的依赖错误给出公开原因，其他错误交给统一错误处理。
func ProjectBlockPlan(err error) (ProjectPurgePlan, error) {
	var block projectBlock
	switch {
	case errors.Is(err, ErrPurgePaused):
		block = "purge_paused"
	case errors.As(err, &block):
	case errors.Is(err, ErrAssetCheckIncomplete), errors.Is(err, ErrProjectPurgeBlocked):
		block = "verification_pending"
	default:
		return ProjectPurgePlan{}, err
	}
	reason := map[projectBlock]string{
		"purge_paused":         "当前服务已暂停永久删除，项目和素材仍保留。",
		"active_task":          "仍有任务、上传或剧本生成未结束，请在任务结束后重试。",
		"recovery_conflict":    "画布的回收状态、批次或分享状态不一致，请先恢复项目核对。",
		"ownership":            "项目中有其他用户或空间的内容，暂时无法永久删除。",
		"linked_content":       "仍有公开作品依赖原画布，或剧本关联其他项目，请核对关联内容。",
		"locked_timeline":      "剪辑时间线仍被锁定，请在处理结束后重试。",
		"verification_pending": "项目归属或文件引用暂时无法确认，请稍后再试。",
	}[block]
	return ProjectPurgePlan{Blocked: true, ReasonCode: string(block), Reason: reason}, nil
}

func (r *projectPurgeRequest) paused() bool {
	if r.manual == nil {
		return projectCleanupPaused()
	}
	return ManualProjectPurgePaused()
}

// 项目确认和原文件队列分别受控，暂停物理删除不影响手动清理项目。
func ManualProjectPurgePaused() bool {
	return common.GetEnvOrDefaultBool("PROJECT_MANUAL_PURGE_DISABLED", false)
}

func validRecoveryGroup(p Project) bool {
	if !p.DeletedAt.Valid || p.DeletedAt.Time.Unix() <= 0 {
		return false
	}
	switch p.TrashPolicy {
	case projectTrashPolicy:
		return legacyTrashBatch.MatchString(p.TrashBatch)
	case unbatchedTrashPolicy:
		return p.TrashBatch == ""
	case 0, legacyProjectWaiting:
		return p.TrashBatch == "" || legacyTrashBatch.MatchString(p.TrashBatch)
	default:
		return false
	}
}

func PreviewProjectPurge(ctx context.Context, actor, teamID, projectID int) (ProjectPurgePlan, error) {
	m := manualProjectPurge{preview: true}
	r := projectPurgeRequest{manual: &m}
	if err := r.run(ctx, actor, teamID, projectID); err != nil {
		return ProjectBlockPlan(err)
	}
	return m.plan, nil
}

func ConfirmProjectPurge(ctx context.Context, actor, teamID, projectID int, revision string, removeUnused bool) error {
	_, err := confirmProjectPurge(ctx, actor, teamID, projectID, revision, removeUnused, nil)
	return err
}

// ConfirmProjectFilePurge 只向调用方交付本次事务已提交的文件 ID。
// 旧客户端仅同意移除来源，不能据此提前清理原件。
func ConfirmProjectFilePurge(ctx context.Context, actor, teamID, projectID int, revision string, canRemove func(StorageFile) bool) ([]int, error) {
	if canRemove == nil {
		return nil, ErrAssetCheckIncomplete
	}
	return confirmProjectPurge(ctx, actor, teamID, projectID, revision, true, canRemove)
}

func confirmProjectPurge(ctx context.Context, actor, teamID, projectID int, revision string, removeUnused bool, canRemove func(StorageFile) bool) ([]int, error) {
	if len(revision) != 64 {
		return nil, ErrProjectPurgeChanged
	}
	m := manualProjectPurge{revision: revision, removeUnused: removeUnused, canRemove: canRemove}
	r := projectPurgeRequest{manual: &m}
	if err := r.run(ctx, actor, teamID, projectID); err != nil {
		return nil, err
	}
	return m.pending, nil
}

// 预览仅做一致性读。确认时在锁内重查项目、子记录、剧本、关联作品、策略和素材归属。
// 危险操作必须基于用户实际看过的清单。仅有数量相同不能证明清单没有变化。
func (m *manualProjectPurge) prepare(tx *gorm.DB, actor int, p Project, ids []int, assets []Asset, links projectLinks) error {
	owners := projectOwners{"project": {p.Id: true}}
	children := map[string][]int{}
	err := visitProjectChildren(tx, &p, ids, !m.preview, func(_ *gorm.DB, row schema.Tabler, ownerIDs []int) error {
		table := row.TableName()
		children[table] = ownerIDs
		owners.add(table, ownerIDs...)
		return nil
	})
	if err != nil {
		return err
	}
	scripts := links.screenplays[p.Id]
	children["screenplay"] = scripts
	owners.add("screenplay", scripts...)
	var works []any
	for _, w := range links.works[p.Id] {
		works = append(works, []any{w.id, w.fields})
	}
	plan := ProjectPurgePlan{Canvases: len(ids), Screenplays: len(scripts), FilesPaused: common.GetEnvOrDefaultBool("ASSET_PURGE_DISABLED", false)}
	// Asset 的 JSON 不包含原件、封面绑定和保护时间。换绑后必须重新预览。
	var bindings [][5]int64
	for _, a := range assets {
		if a.DeletedAt.Valid || a.IsAuxiliary() || a.SourceRemovedAt > 0 && a.LibraryCategory == "" {
			continue
		}
		plan.Total++
		bindings = append(bindings, [5]int64{int64(a.Id), int64(a.FileId), int64(a.CoverFileId), a.RecycleAfter, a.LastUnreferencedAt})
		if a.LibraryCategory != "" {
			plan.Library++
		}
	}
	unused, err := unusedProjectSources(tx, actor, p, assets, owners, !m.preview)
	if err != nil {
		return err
	}
	plan.Unused = len(unused)
	plan.InUse = plan.Total - plan.Library - plan.Unused
	if plan.InUse < 0 {
		return ErrAssetCheckIncomplete
	}
	raw, err := common.Marshal([]any{actor, p.Id, p.UserId, p.TeamId, p.Name, p.TrashBatch, p.TrashAssets, p.TrashPolicy, p.TrashExpiresAt, p.DeletedAt, children, works, assets, bindings, unused, plan.FilesPaused, m.policy.Revision})
	if err != nil {
		return err
	}
	plan.Revision = digest(string(raw))
	m.plan = plan
	if m.preview {
		return nil
	}
	if m.revision != plan.Revision {
		return ErrProjectPurgeChanged
	}
	if m.removeUnused && len(unused) > 0 {
		if m.canRemove != nil {
			m.confirmed = unused
		}
		return removeProjectSources(tx, actor, p, unused, m.policy)
	}
	return nil
}

// 项目及画布的引用已在同一事务内解除。只复核刚刚锁定并标记的来源，
// 共享或无法核实的文件保留。此处只写持久队列，绝不在事务提交前删除对象。
func (m *manualProjectPurge) queueFiles(tx *gorm.DB, p Project) error {
	if m.preview || !m.removeUnused || m.canRemove == nil {
		return nil
	}
	for group := range slices.Chunk(m.confirmed, AssetRemovalLimit) {
		batch := assetPurgeBatch{mode: purgeProjectSource, projectID: p.Id, userID: p.UserId, teamID: p.TeamId, ids: group, canRemove: m.canRemove}
		if err := batch.execute(tx); err != nil {
			return err
		}
		m.pending = append(m.pending, batch.result.PendingFileIDs...)
	}
	return nil
}

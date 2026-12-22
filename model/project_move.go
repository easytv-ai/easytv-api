package model

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"sort"
	"strconv"
	"strings"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrProjectMoveChanged = errors.New("项目、素材或权限已变化，请重新检查后再移动")
	ErrProjectMoveBlocked = errors.New("存在目标空间无法使用的素材、未确认的依赖或进行中的任务，请先处理后再移动")
)

type ProjectMovePlan struct {
	MovableCount      int           `json:"movable_count"`
	RetainedCount     int           `json:"retained_count"`
	ReplacementCount  int           `json:"replacement_count"`
	AdditionalBytes   int64         `json:"additional_bytes"`
	CanMove           bool          `json:"can_move"`
	Revision          string        `json:"revision"`
	Blockers          moveLocations `json:"blockers,omitempty"`
	BlockersTruncated bool          `json:"blockers_truncated,omitempty"`
	CanCopyCurrent    bool          `json:"can_copy_current"`
	CopyBlockedReason string        `json:"copy_blocked_reason,omitempty"`
	CopiedProjectId   int           `json:"-"`
}

// 迁移不重写任务计费空间。只有同作者且文件和来源都一致的终态主输出可重新核验，
// 不把团队素材、打包附件或仅 URL 相同的副本当成已移动的结果。
const movedResultSource = `asset.origin_project_id>0 AND COALESCE(asset.project_id,0) IN (0,asset.origin_project_id)
 AND COALESCE(asset.import_from,0)=0 AND COALESCE(asset.purpose,'')='' AND asset.url<>''`

const movedGenerationResult = `(` + movedResultSource + `
 AND asset.source='generated' AND t.user_id=asset.user_id AND t.team_id<>asset.team_id
 AND t.status='succeeded' AND t.id=asset.task_id AND t.result_asset_id=asset.id AND BINARY t.result_url=asset.url
 AND (t.project_id=asset.origin_project_id OR (COALESCE(t.project_id,0)=0 AND EXISTS(
 SELECT 1 FROM canvas cv WHERE cv.id=t.canvas_id AND cv.project_id=asset.origin_project_id AND cv.user_id=asset.user_id))))`

const movedComposeResult = `(` + movedResultSource + `
 AND asset.source='compose' AND j.user_id=asset.user_id AND j.team_id<>asset.team_id
 AND j.status=2 AND j.output_asset_id=asset.id AND BINARY j.output_url=asset.url
 AND EXISTS(SELECT 1 FROM canvas cv WHERE cv.id=j.canvas_id AND cv.project_id=asset.origin_project_id AND cv.user_id=asset.user_id))`

type projectMoveScan struct {
	ProjectMovePlan
	project          Project
	target           int
	hash             hash.Hash
	ids, subjects    map[int]moveLocations
	urls             map[string]moveLocations
	position         ProjectMoveBlocker
	activeCanvases   int
	liveBlocked      bool
	results          map[int]bool
	outputTasks      map[int]GenerationTask
	taskBackfill     map[int]int
	shared           map[int]bool
	mediaProofs      []int
	copySources      map[int]bool
	copyTimelines    map[int]CanvasTimeline
	copyCanvasHashes map[int]string
	move             []int
	clearShare       bool
}

func newProjectMoveScan(p Project, target int) *projectMoveScan {
	s := &projectMoveScan{
		project: p, target: target, hash: sha256.New(),
		ids: map[int]moveLocations{}, subjects: map[int]moveLocations{}, urls: map[string]moveLocations{},
		results: map[int]bool{}, outputTasks: map[int]GenerationTask{}, taskBackfill: map[int]int{}, shared: map[int]bool{}, copySources: map[int]bool{}, position: ProjectMoveBlocker{Kind: "cover"},
	}
	s.record("project", p.Id, p.UserId, p.TeamId, p.Name, p.UpdatedAt, p.CoverUrl, target)
	s.url(p.CoverUrl)
	return s
}

// 只返回摘要，不在接口、日志或令牌中暴露他人素材地址和画布数据。
func (s *projectMoveScan) record(fields ...any) { _ = json.NewEncoder(s.hash).Encode(fields) }

func (s *projectMoveScan) url(raw string) {
	if raw = strings.TrimSpace(raw); raw != "" {
		s.urls[raw] = s.urls[raw].add(s.position)
	}
}

func (s *projectMoveScan) document(raw string) {
	if strings.TrimSpace(raw) == "" {
		return
	}
	var v any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if !json.Valid([]byte(raw)) || dec.Decode(&v) != nil {
		s.block("format")
		return
	}
	if !s.position.historical() && !copyDocumentSupported(v, s.position.Kind) {
		s.CopyBlockedReason = "unsupported"
	}
	switch v.(type) {
	case map[string]any, []any:
		s.walk(v, "")
	default:
		s.block("format")
	}
}

func (s *projectMoveScan) walk(v any, key string) {
	asset := strings.HasSuffix(key, "assetid") || strings.HasSuffix(key, "assetids")
	subject := strings.HasSuffix(key, "subjectid") || strings.HasSuffix(key, "subjectids")
	switch x := v.(type) {
	case []any:
		for _, child := range x {
			s.walk(child, key)
		}
		return
	case map[string]any:
		if asset || subject {
			s.block("format")
			return
		}
		for k, child := range x {
			s.walk(child, strings.ToLower(strings.ReplaceAll(k, "_", "")))
		}
		return
	case nil:
		return
	}
	var raw string
	switch x := v.(type) {
	case json.Number:
		raw = x.String()
	case string:
		raw = strings.TrimSpace(x)
	}
	if asset || subject {
		if raw == "0" || v == "" {
			return
		}
		id, err := strconv.Atoi(raw)
		if err != nil || id <= 0 {
			s.block("format")
			return
		}
		if asset {
			s.ids[id] = s.ids[id].add(s.position)
		} else {
			s.subjects[id] = s.subjects[id].add(s.position)
		}
		return
	}
	if key == "src" || strings.HasSuffix(key, "url") || strings.HasSuffix(key, "urls") || (key == "content" && (strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "/upload/"))) {
		s.url(raw)
	}
}

func moveIDs[V any](ids map[int]V) []int {
	out := make([]int, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Ints(out)
	return out
}

func (s *projectMoveScan) matchesTask(a Asset) bool {
	t := s.outputTasks[a.Id]
	return t.Id > 0 && (a.TaskId == 0 || a.TaskId == t.Id) && t.ResultUrl == a.Url
}

func (s *projectMoveScan) ownsSource(a Asset) bool {
	return a.UserId == s.project.UserId && (a.OriginProjectId == 0 || a.OriginProjectId == s.project.Id) &&
		(a.ProjectId == s.project.Id || a.ProjectId == 0 && s.results[a.Id])
}

// 同一资产可能同时出现在画布、时间线、历史版本和封面中，只计一次。
// 目标团队不能通过移动项目取得作者的其他私人资产，也不继承原团队成员的资产权限。
func (s *projectMoveScan) classify(assets []Asset) {
	handled := map[int]bool{}
	known := map[string]bool{}
	usable := map[string]bool{}
	copyURL := map[string]int{}
	for _, a := range assets {
		s.record("asset", a.Id, a.UserId, a.TeamId, a.ProjectId, a.OriginProjectId, a.TaskId, a.FileId, a.CoverFileId, a.ImportFrom, a.Url, a.CoverUrl, a.Size, a.DeletedAt.Valid, a.LibraryCategory, s.shared[a.Id], a.SourceRemoveReason)
		owned := a.UserId == s.project.UserId
		belongs := s.ownsSource(a)
		if owned && a.ProjectId == s.project.Id && !belongs {
			s.block("owner")
			continue
		}
		referenced := s.ids[a.Id] != nil || s.urls[a.Url] != nil || s.urls[a.CoverUrl] != nil
		if s.ids[a.Id] != nil {
			handled[a.Id] = true
		}
		if !belongs && !referenced {
			continue
		}
		moving := belongs && a.TeamId == s.project.TeamId
		target := a.TeamId == s.target && (s.target > 0 || owned)
		// 导入副本授权只对原空间生效，不能用移动项目给新空间续权。
		if moving && a.ImportFrom > 0 {
			moving = false
		}
		if moving {
			if a.LibraryCategory != "" || s.shared[a.Id] {
				// 阻止直接移动，允许继续预览经授权的“仅复制当前版本”。
				s.ReplacementCount++
				s.Blockers = s.Blockers.add(ProjectMoveBlocker{Kind: "project", Reason: "shared"})
			} else {
				s.move = append(s.move, a.Id)
				if a.Source == AssetSourceGenerated && a.TaskId == 0 && s.matchesTask(a) {
					s.taskBackfill[a.Id] = s.outputTasks[a.Id].Id
				}
				if a.MediaPurgeProof != "" && a.DeletedAt.Valid {
					s.mediaProofs = append(s.mediaProofs, a.Id)
				}
				if !a.DeletedAt.Valid && a.Size > 0 {
					s.AdditionalBytes += a.Size
				}
			}
		}
		valid := !a.DeletedAt.Valid && a.SourceRemoveReason != "expired" && (moving || target)
		if valid && !moving && referenced {
			s.RetainedCount++
		}
		if valid && moving && s.ids[a.Id].live() {
			s.copySources[a.Id] = true
		}
		blocked := (!moving && !target && belongs) || (s.ids[a.Id] != nil && !valid)
		if blocked {
			s.ReplacementCount++
			s.report("asset", s.ids[a.Id])
			if !referenced {
				s.report("asset", moveLocations{{Kind: "project"}})
			}
		}
		for _, addr := range []string{a.Url, a.CoverUrl} {
			if addr != "" && s.urls[addr] != nil {
				if valid {
					if !usable[addr] && moving && s.urls[addr].live() {
						copyURL[addr] = a.Id
					} else if target {
						delete(copyURL, addr)
					}
					usable[addr] = true
				}
				if blocked {
					known[addr] = true
				}
			}
		}
	}
	for _, id := range moveIDs(s.ids) {
		if !handled[id] {
			s.ReplacementCount++
			s.report("asset", s.ids[id])
		}
	}
	for _, id := range copyURL {
		s.copySources[id] = true
	}
	for _, addr := range s.sortedURLs() {
		if !usable[addr] {
			if !known[addr] {
				s.ReplacementCount++
			}
			s.report("asset", s.urls[addr])
		} else if known[addr] && len(s.Blockers) == 0 {
			// 未能以可用 URL 解释的项目级归属冲突不可静默放行。
			s.report("asset", moveLocations{{Kind: "project"}})
		}
	}
	s.MovableCount = len(s.move)
	s.CanMove = s.ReplacementCount == 0
	s.finishBlockers()
	s.record("result", s.MovableCount, s.RetainedCount, s.ReplacementCount, s.AdditionalBytes)
	s.Revision = hex.EncodeToString(s.hash.Sum(nil))
}

func (s *projectMoveScan) sortedURLs() []string {
	urls := make([]string, 0, len(s.urls))
	for url := range s.urls {
		urls = append(urls, url)
	}
	sort.Strings(urls)
	return urls
}

// ProjectMove 预览只读，实际执行在同一事务按相同口径重算。没有 revision 的旧客户端
// 仍须通过权限和依赖检查。历史扣费及其他成员的资产不随项目改属。
func ProjectMove(ctx context.Context, authorId, projectId, target int, revision string, preview bool) (*ProjectMovePlan, error) {
	return projectMove(ctx, authorId, projectId, target, revision, preview, false)
}

func CopyCurrentProject(ctx context.Context, authorId, projectId, target int, revision string) (*ProjectMovePlan, error) {
	if revision == "" {
		return nil, ErrProjectMoveChanged
	}
	return projectMove(ctx, authorId, projectId, target, revision, false, true)
}

func projectMove(ctx context.Context, authorId, projectId, target int, revision string, preview, copyCurrent bool) (*ProjectMovePlan, error) {
	if authorId <= 0 || projectId <= 0 || target < 0 {
		return nil, ErrNotFound
	}
	var plan ProjectMovePlan
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		read := tx
		if !preview {
			read = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Session(&gorm.Session{})
		}
		// 与直接引入素材保持相同锁序。不能把旧版“作者可移回”当成额外复制权限。
		if copyCurrent && target > 0 {
			if _, err := LockAssetImportScope(tx, authorId, target); err != nil {
				return err
			}
		}
		var sourceAccess projectCopyAccess
		if copyCurrent && target == 0 {
			if err := sourceAccess.load(read, authorId); err != nil {
				return err
			}
		}
		var member TeamMember
		if target > 0 {
			if err := read.Where("user_id = ? AND team_id = ?", authorId, target).First(&member).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrNotTeamMember
				}
				return err
			}
			if member.EffectivePermission() == TeamPermViewer {
				return ErrProjectMoveBlocked
			}
		}
		var p Project
		if err := read.Where("id = ? AND user_id = ?", projectId, authorId).First(&p).Error; err != nil {
			return wrapNotFound(err)
		}
		if p.TeamId == target {
			return ErrProjectMoveChanged
		}
		if p.TeamId > 0 && target > 0 {
			return ErrProjectMoveBlocked
		}
		scan := newProjectMoveScan(p, target)
		if copyCurrent {
			scan.copyTimelines = map[int]CanvasTimeline{}
			scan.copyCanvasHashes = map[int]string{}
		}
		scan.record("member", member.Id, member.EffectivePermission())
		if err := scan.readDependencies(read); err != nil {
			return err
		}
		if scan.CanCopyCurrent && target == 0 && (preview || copyCurrent) {
			if preview {
				if err := sourceAccess.load(read, authorId); err != nil {
					return err
				}
			}
			if !sourceAccess.allowed(p.TeamId) {
				scan.CanCopyCurrent, scan.CopyBlockedReason = false, "team"
			}
		}
		plan = scan.ProjectMovePlan
		if preview {
			return nil
		}
		if revision != "" && revision != scan.Revision {
			return ErrProjectMoveChanged
		}
		if copyCurrent {
			if !scan.CanCopyCurrent {
				return ErrProjectMoveBlocked
			}
			id, err := scan.copyCurrent(tx)
			plan.CopiedProjectId = id
			return err
		}
		if !scan.CanMove {
			return ErrProjectMoveBlocked
		}
		if p.TeamId > 0 {
			if err := archiveProjectPeers(tx, p); err != nil {
				return err
			}
		}
		result := tx.Model(&Project{}).Where("id = ? AND user_id = ? AND team_id = ?", projectId, authorId, p.TeamId).
			Updates(map[string]any{"team_id": target, "updated_at": common.GetTimestamp()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrProjectMoveChanged
		}
		// 已公开的个人画布转入团队后不延续原链接，移回时同理。
		if scan.clearShare {
			if err := tx.Unscoped().Model(&Canvas{}).Where("project_id = ?", projectId).
				Updates(map[string]any{"share_enabled": false, "share_token": ""}).Error; err != nil {
				return err
			}
		}
		if len(scan.move) == 0 {
			return nil
		}
		verified, err := lockProjectMediaProofs(tx, scan.mediaProofs)
		if err != nil {
			return err
		}
		for _, assetID := range moveIDs(scan.taskBackfill) {
			r := tx.Unscoped().Model(&Asset{}).Where("id=? AND user_id=? AND team_id=? AND COALESCE(task_id,0)=0", assetID, authorId, p.TeamId).Update("task_id", scan.taskBackfill[assetID])
			if r.Error != nil {
				return r.Error
			}
			if r.RowsAffected != 1 {
				return ErrProjectMoveChanged
			}
		}
		// 补齐核实过的旧任务来源。任务保留原计费空间，不会再因 team_id 改变而失去项目关联。
		result = tx.Unscoped().Model(&Asset{}).Where("user_id = ? AND team_id = ? AND id IN ?", authorId, p.TeamId, scan.move).Updates(map[string]any{
			"team_id": target, "project_id": p.Id, "origin_project_id": p.Id,
		})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != int64(len(scan.move)) {
			return ErrProjectMoveChanged
		}
		return refreshProjectMediaProofs(tx, verified, authorId, target)
	}, &sql.TxOptions{ReadOnly: preview})
	if err != nil {
		return nil, err
	}
	return &plan, nil
}

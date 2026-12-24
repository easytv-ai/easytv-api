package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type nodeNaming struct {
	Title, MediaName, Tag, Label, Kind, Model string
}

func graphNames(raw string) map[string]nodeNaming {
	var graph struct {
		Nodes []struct {
			ID   string
			Data json.RawMessage
		}
	}
	if json.Unmarshal([]byte(raw), &graph) != nil {
		return nil
	}
	out := make(map[string]nodeNaming)
	for _, n := range graph.Nodes {
		var d nodeNaming
		if n.ID != "" && json.Unmarshal(n.Data, &d) == nil && (d.Kind == "video" || d.Kind == "image" || d.Kind == "audio" || d.Kind == "panorama") {
			out[n.ID] = d
		}
	}
	return out
}

func cleanNodeName(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`\/:*?"<>|`, r) {
			return ' '
		}
		return r
	}, s))
	runes := []rune(s)
	return string(runes[:min(len(runes), 40)])
}

var defaultNodeLabel = regexp.MustCompile(`(?i)^((图片|视频|音频|全景图)(节点)?|(image|audio|video)\s*(node)?)\s*([0-9]+)$`)
var fileExt = regexp.MustCompile(`^\.[a-zA-Z0-9]{1,8}$`)
var machineName = regexp.MustCompile(`(?i)^(GT[0-9]{8}|seedance|easy[ -]?tv|qwen[ -]?image|veo[ -]?[0-9]|kling[ -]?[0-9]|https?:|data:|blob:)`)

func (d nodeNaming) base(t *GenerationTask) string {
	if s := cleanNodeName(t.NodeName); s != "" {
		return s
	}
	if s := cleanNodeName(d.MediaName); s != "" {
		return s
	}
	for _, s := range []string{d.Tag, d.Label} {
		s = strings.TrimSpace(s)
		if s != "" && !strings.EqualFold(s, t.Model) && !strings.EqualFold(s, d.Model) && !defaultNodeLabel.MatchString(s) && !machineName.MatchString(s) && !fileExt.MatchString(path.Ext(s)) {
			if clean := cleanNodeName(s); clean != "" {
				return clean
			}
		}
	}
	// 不将私人任务提示词带入团队共享名称。
	if t.TeamId == 0 && !machineName.MatchString(strings.TrimSpace(t.Prompt)) {
		if words := strings.FieldsFunc(t.Prompt, func(r rune) bool { return strings.ContainsRune("，。！？；,;!\n", r) }); len(words) > 0 && !strings.HasPrefix(strings.TrimSpace(words[0]), "{") {
			if s := []rune(cleanNodeName(words[0])); len(s) > 0 {
				return string(s[:min(len(s), 14)])
			}
		}
	}
	if m := defaultNodeLabel.FindStringSubmatch(strings.TrimSpace(d.Label)); m != nil {
		return strings.TrimSuffix(strings.TrimSuffix(m[1], "节点"), "Node") + " " + m[len(m)-1]
	}
	kind := map[string]string{"video": "视频", "image": "图片", "audio": "音频"}[t.Type]
	return fmt.Sprintf("%s %02d", kind, t.Id)
}

func (a *Asset) versionName() string {
	ext := path.Ext(a.OriginalName)
	if !fileExt.MatchString(ext) {
		ext = ""
	}
	return fmt.Sprintf("%s · V%02d%s", a.NodeName, a.NodeVersion, ext)
}

func (a *Asset) setNodeName(t *GenerationTask, d nodeNaming, prev *Asset) {
	a.NodeCanvasId, a.NodeKey, a.NodeVersion = t.CanvasId, t.NodeId, prev.NodeVersion+1
	a.NodeBase = prev.NodeBase
	if a.NodeBase == "" {
		a.NodeBase = d.base(t)
	}
	a.NodeName = cleanNodeName(d.Title)
	if a.NodeName == "" {
		a.NodeName = a.NodeBase
	}
	// 历史没有手改标记。只接管严格等于本条任务号（含可选扩展名）的系统文件名。
	ext := path.Ext(a.Name)
	if a.NameManual || t.TaskNo == "" || (a.Name != t.TaskNo && !(fileExt.MatchString(ext) && a.Name == t.TaskNo+ext)) {
		a.NameManual = true
		return
	}
	a.OriginalName = a.Name
	a.Name = a.versionName()
}

// 与保存草稿共用画布行锁。版本号只在成功产物事务内分配，软删除、撤回、切换历史都不回收编号。
func InsertGenerationAsset(tx *gorm.DB, t *GenerationTask, a *Asset) error {
	if t.CanvasId <= 0 || t.NodeId == "" || a.Source != AssetSourceGenerated || a.TaskId != t.Id || a.UserId != t.UserId || a.TeamId != t.TeamId || a.Type != t.Type {
		return a.InsertTx(tx)
	}
	var cv Canvas
	lock := clause.Locking{Strength: "UPDATE"}
	err := tx.Unscoped().Clauses(lock).Select("id,graph,user_id,project_id").Where("id=?", t.CanvasId).
		Where("(project_id=0 AND ?=0) OR EXISTS (SELECT 1 FROM project p WHERE p.id=canvas.project_id AND p.team_id=?)", t.TeamId, t.TeamId).Take(&cv).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return a.InsertTx(tx)
	}
	if err != nil {
		return err
	}
	if t.ProjectId > 0 && cv.ProjectId != t.ProjectId || t.TeamId == 0 && cv.UserId != t.UserId {
		return a.InsertTx(tx)
	}
	var prev Asset
	if err = tx.Unscoped().Clauses(lock).Select("node_version,node_base").Where("node_canvas_id=? AND node_key=? AND BINARY node_key=? AND type=?", t.CanvasId, t.NodeId, t.NodeId, t.Type).Order("node_version DESC").Limit(1).Find(&prev).Error; err != nil {
		return err
	}
	a.setNodeName(t, graphNames(cv.Graph)[t.NodeId], &prev)
	return a.InsertTx(tx)
}

// 仅根据任务所属画布和节点同步，绝不根据 graph 携带的任意 assetId 修改其他节点或上传原件。
func syncNodeNames(tx *gorm.DB, canvas int, before, after string) error {
	old, next := graphNames(before), graphNames(after)
	var keys []string
	for id, d := range next {
		if d.Title != old[id].Title {
			keys = append(keys, id)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	var rows []Asset
	err := tx.Model(&Asset{}).Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("id,node_key,node_base,node_name,name_manual,original_name,node_version").
		Where("node_canvas_id=? AND node_key IN ? AND source='generated' AND node_version>0", canvas, keys).
		Where("EXISTS (SELECT 1 FROM canvas c LEFT JOIN project p ON p.id=c.project_id WHERE c.id=asset.node_canvas_id AND (p.team_id=asset.team_id OR (c.project_id=0 AND asset.team_id=0)) AND (asset.team_id>0 OR c.user_id=asset.user_id))").
		Order("id").Find(&rows).Error
	if err != nil {
		return err
	}
	for _, a := range rows {
		d, ok := next[a.NodeKey]
		if !ok || d.Title == old[a.NodeKey].Title {
			continue
		}
		title := cleanNodeName(d.Title)
		if title == "" {
			title = a.NodeBase
		}
		if title == a.NodeName {
			continue
		}
		a.NodeName = title
		changes := map[string]any{"node_name": title}
		if !a.NameManual {
			changes["name"] = a.versionName()
		}
		if err := tx.Model(&Asset{}).Where("id=?", a.Id).Updates(changes).Error; err != nil {
			return err
		}
	}
	return nil
}

// 老数据按成功产物入库顺序补齐。缺失 task_id 仅允许以同空间、同所有者、同结果地址唯一反查。
func backfillAssetNames(db *gorm.DB) error {
	const source = ` FROM asset a JOIN generation_task t ON t.result_asset_id=a.id AND t.user_id=a.user_id AND t.team_id=a.team_id AND t.type=a.type AND t.status='succeeded' AND BINARY t.result_url=a.url
 AND (t.id=a.task_id OR (COALESCE(a.task_id,0)=0 AND NOT EXISTS(SELECT 1 FROM generation_task x WHERE x.result_asset_id=a.id AND x.id<>t.id)))
 JOIN canvas c ON c.id=t.canvas_id LEFT JOIN project p ON p.id=c.project_id
 WHERE a.source='generated' AND a.node_version=0 AND t.node_id<>'' AND (t.project_id=0 OR t.project_id=c.project_id)
 AND (p.team_id=a.team_id OR (c.project_id=0 AND a.team_id=0)) AND (a.team_id>0 OR c.user_id=a.user_id)`
	cursor := 0
	for {
		var ids []int
		if err := db.Raw("SELECT DISTINCT t.canvas_id"+source+" AND t.canvas_id>? ORDER BY t.canvas_id LIMIT 100", cursor).Scan(&ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		for _, id := range ids {
			cursor = id
			if err := db.Transaction(func(tx *gorm.DB) error {
				var cv Canvas
				if err := tx.Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).Select("id,graph").Where("id=?", id).Take(&cv).Error; err != nil {
					return err
				}
				names := graphNames(cv.Graph)
				// 按画布读取一次旧版本上限，逐条更新时不再反复扫描该画布。
				var previous []Asset
				if err := tx.Unscoped().Select("node_key,type,node_version,node_base").Where("node_canvas_id=?", id).Order("node_version").Find(&previous).Error; err != nil {
					return err
				}
				type series struct{ key, kind string }
				latest := make(map[series]Asset)
				for _, a := range previous {
					latest[series{a.NodeKey, a.Type}] = a
				}
				var results []struct {
					GenerationTask
					Name, OriginalName string
					NameManual         bool
				}
				if err := tx.Raw("SELECT t.id,t.task_no,t.team_id,t.type,t.model,t.node_id,t.canvas_id,t.result_asset_id,LEFT(t.prompt,128) AS prompt,a.name,a.name_manual,a.original_name"+source+" AND t.canvas_id=? ORDER BY a.id", id).Scan(&results).Error; err != nil {
					return err
				}
				for _, t := range results {
					key := series{t.NodeId, t.Type}
					prev := latest[key]
					a := Asset{Id: t.ResultAssetId, Name: t.Name, NameManual: t.NameManual, OriginalName: t.OriginalName}
					a.setNodeName(&t.GenerationTask, names[t.NodeId], &prev)
					latest[key] = a
					// 与并发手动改名共存，原名已变化时只补来源。
					changes := map[string]any{"node_canvas_id": id, "node_key": a.NodeKey, "node_version": a.NodeVersion, "node_base": a.NodeBase, "node_name": a.NodeName}
					if a.NameManual {
						changes["name_manual"] = true
					} else {
						changes["name"] = gorm.Expr("IF(name_manual,name,?)", a.Name)
						changes["original_name"] = gorm.Expr("IF(name_manual,original_name,?)", a.OriginalName)
					}
					if err := tx.Unscoped().Model(&a).Where("node_version=0").Updates(changes).Error; err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
}

// 先按同一来源分组再分页，不能只在前端合并当前页。无可靠来源的资产各自一组。
func versionPage(filter AssetFilter, page *common.PageInfo) (map[int]int, int64, error) {
	const key = "CASE WHEN node_version>0 THEN CONCAT('n',node_canvas_id,':',type,':',HEX(node_key)) ELSE CONCAT('a',asset.id) END"
	var total int64
	if err := assetListQuery(filter).Select("COUNT(DISTINCT " + key + ")").Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []struct{ ID, N int }
	if err := assetListQuery(filter).Select("MAX(asset.id) AS id,COUNT(*) AS n").Group(key).Order("MAX(asset.id) DESC").Limit(page.GetPageSize()).Offset(page.GetStartIdx()).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	counts := make(map[int]int)
	for _, row := range rows {
		counts[row.ID] = row.N
	}
	return counts, total, nil
}

func AssetNames(user, team int, ids []int) ([]Asset, error) {
	var rows []Asset
	err := inAssetLibrarySpace(DB.Model(&Asset{}), user, team).Select("id,user_id,type,name,original_name,name_manual,node_name,node_base,node_canvas_id,node_key,node_version,source,duration,created_at,cover_url").
		Where("id IN ? AND COALESCE(purpose,'')<>'auxiliary' AND COALESCE(source_remove_reason,'')<>'expired'", ids).Find(&rows).Error
	return rows, err
}

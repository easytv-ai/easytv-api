package service

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"easytv-api/model"
)

// 主体库：角色 / 场景 / 道具的参考图与描述，画布任务与策划案引用它保持一致性。

// TeamIdOf 用户所属团队（不在团队里返回 0）。
func TeamIdOf(userId int) int {
	m, err := model.GetTeamMembership(userId)
	if err != nil || m == nil {
		return 0
	}
	return m.TeamId
}

// subjectViewPrompts 三视图 / 表情表的生成角度。
// 不要写「角色设定图」「三连」这类词：模型会画成海报拼贴，三张图就成了三个不同的人。
var subjectViewPrompts = map[string][]subjectView{
	model.SubjectKindCharacter: {
		{"正面", "正面全身，站姿，只画这一个角色，干净纯色背景，不要文字，不要拼贴，不要多个人"},
		{"侧面", "左侧面全身，站姿，只画这一个角色，干净纯色背景，不要文字，不要拼贴，不要多个人"},
		{"表情", "同一张脸并排画出喜悦、平静、愤怒三种表情，五官和发型一致，干净纯色背景，不要文字，不要换成别的人"},
		{"背面", "背面全身站姿，镜头正对后背，清楚展示发型、服饰背部和体态，纯色背景，不要文字或拼贴"},
		{"面部", "平视正脸近景，表情自然，五官和发际线清晰，均匀柔光，干净背景，不要文字或拼贴"},
	},
	model.SubjectKindScene: {
		{"全景", "全景，环境氛围完整，无人物，不要文字"},
		{"中景", "中景，主要陈设清晰，无人物，不要文字"},
		{"细节", "局部细节特写，材质与光线清晰，无人物，不要文字"},
	},
	model.SubjectKindProp: {
		{"正面", "正面，居中，只画这一个道具，干净纯色背景，不要文字"},
		{"侧面", "45 度侧面，只画这一个道具，干净纯色背景，不要文字"},
		{"细节", "局部细节特写，材质清晰，不要文字"},
	},
}

// subjectImageModel 主体参考图优先用能吃参考图的图片模型，侧面 / 表情才能锁住正面那个人。
// 调用方指定的模型本身支持参考图时沿用；否则取定价表里第一个支持的。都没有时退回原模型，三张同时文生图。
func subjectImageModel(preferred string) (string, bool) {
	if preferred != "" && ImageInputModeOf(preferred) != model.ImageInputNone && FindProvider(model.TaskTypeImage, preferred) != nil {
		return preferred, true
	}
	prices, _ := model.GetModelPrices(true)
	for _, p := range prices {
		if p.Type != model.TaskTypeImage || p.EffectiveImageInput() == model.ImageInputNone {
			continue
		}
		if FindProvider(model.TaskTypeImage, p.Model) != nil {
			return p.Model, true
		}
	}
	if preferred == "" {
		preferred = PickDefaultModel(model.TaskTypeImage)
	}
	return preferred, preferred != "" && ImageInputModeOf(preferred) != model.ImageInputNone
}

func subjectPrompt(look, suffix string, withRef bool) string {
	prompt := suffix
	if desc := strings.TrimSpace(look); desc != "" {
		prompt = desc + "，" + suffix
	}
	if withRef {
		prompt += "。严格沿用参考图中的同一个主体，保持结构、材质、配色和关键细节一致。如有人物，五官、发型、体型、服装保持一致，不要重新设计"
	}
	return prompt
}

func subjectNodePrefix(nodeId string) (string, bool) {
	if !strings.HasPrefix(nodeId, "subject-") {
		return "", false
	}
	rest := strings.TrimPrefix(nodeId, "subject-")
	i := strings.Index(rest, "-")
	if i <= 0 {
		return "", false
	}
	return "subject-" + rest[:i] + "-", true
}

func subjectWaitTarget(params string) (string, int) {
	var target struct {
		Node string `json:"subject_wait"`
		Id   int    `json:"subject_anchor_id"`
	}
	if json.Unmarshal([]byte(params), &target) != nil {
		return "", 0
	}
	return target.Node, target.Id
}

// ContinueSubjectViews 第一张参考图成功后，把挂起的侧面 / 表情带上这张图提交。
func ContinueSubjectViews(taskId int) {
	t, err := model.GetTaskById(taskId)
	if err != nil || t.Status != model.TaskStatusSucceeded || t.ResultAssetId <= 0 {
		return
	}
	releaseSubjectViews(t, true)
}

// AbortWaitingSubjectViews 第一张失败或取消时，把还在排队的后续视图退掉，避免空等超时。
func AbortWaitingSubjectViews(t *model.GenerationTask) {
	if t == nil {
		return
	}
	releaseSubjectViews(t, false)
}

func releaseSubjectViews(anchor *model.GenerationTask, submit bool) {
	prefix, ok := subjectNodePrefix(anchor.NodeId)
	if !ok {
		return
	}
	var waiting []*model.GenerationTask
	model.DB.Where("user_id = ? AND team_id = ? AND status = ? AND node_id LIKE ? AND inputs = ?", anchor.UserId, anchor.TeamId, model.TaskStatusPending, prefix+"%", "[]").Find(&waiting)
	inputs := "[]"
	if submit {
		b, _ := json.Marshal([]map[string]any{{"asset_id": anchor.ResultAssetId, "role": "image"}})
		inputs = string(b)
	}
	for _, w := range waiting {
		node, id := subjectWaitTarget(w.Params)
		if node != anchor.NodeId || (id > 0 && id != anchor.Id) {
			continue
		}
		if !submit {
			_ = FailTask(w.Id, "参考图基准生成失败，后续视图已取消")
			continue
		}
		res := model.DB.Model(&model.GenerationTask{}).Where("id = ? AND status = ? AND inputs = ?", w.Id, model.TaskStatusPending, "[]").Update("inputs", inputs)
		if res.Error != nil || res.RowsAffected == 0 {
			continue
		}
		w.Inputs = inputs
		provider := FindProvider(w.Type, w.Model)
		if provider == nil {
			_ = FailTask(w.Id, "图片模型暂未接入")
			continue
		}
		if err := provider.Submit(w); err != nil {
			_ = FailTask(w.Id, err.Error())
		}
	}
}

// ResumeSubjectViews 进程在第一张完成、后续还没提交时重启的补偿。超时扫描之前跑，避免挂起的视图被判超时。
func ResumeSubjectViews() {
	var waiting []*model.GenerationTask
	model.DB.Where("status = ? AND node_id LIKE ? AND params LIKE ? AND inputs = ?", model.TaskStatusPending, "subject-%", "%subject_wait%", "[]").
		Limit(100).Find(&waiting)
	seen := map[string]bool{}
	for _, w := range waiting {
		node, id := subjectWaitTarget(w.Params)
		key := fmt.Sprintf("%d:%d:%s:%d", w.UserId, w.TeamId, node, id)
		if node == "" || seen[key] {
			continue
		}
		seen[key] = true
		var anchor model.GenerationTask
		q := model.DB.Where("user_id = ? AND team_id = ? AND node_id = ?", w.UserId, w.TeamId, node)
		if id > 0 {
			q = q.Where("id = ?", id)
		}
		err := q.Order("id desc").First(&anchor).Error
		if err != nil {
			continue
		}
		switch anchor.Status {
		case model.TaskStatusSucceeded:
			ContinueSubjectViews(anchor.Id)
		case model.TaskStatusFailed, model.TaskStatusCancelled:
			AbortWaitingSubjectViews(&anchor)
		}
	}
}

type SubjectTaskOptions struct {
	Versions map[int]int
	Looks    map[string]string
	// 仅在视频任务确有可用音色时读取网关能力，用户手选的音频优先。
	AllowVoice func(roles []string) bool
}

func subjectAppearance(s *model.Subject, name string) ([]model.SubjectRef, string) {
	refs := s.ParseRefs()
	desc := strings.TrimSpace(s.Prompt)
	if desc == "" {
		desc = strings.TrimSpace(s.Look)
	}
	if name != "" {
		for _, variant := range s.Variants() {
			if variant.Name != name {
				continue
			}
			if len(variant.Refs) > 0 {
				refs = variant.Refs
			}
			if desc != "" {
				desc += "，"
			}
			desc += "造型：" + variant.Name
			if detail := strings.TrimSpace(variant.Look); detail != "" {
				desc += "（" + detail + "）"
			}
			break
		}
	}
	if len(refs) == 0 && s.CoverAssetId > 0 {
		refs = []model.SubjectRef{{AssetId: s.CoverAssetId, Url: s.CoverUrl}}
	}
	return refs, desc
}

// 旧版本也可能带有来自其他空间的素材，引用时按当前主体的归属与共享关联重新校验。
func subjectAssetAvailable(s *model.Subject, assetID int, kind string) bool {
	asset, err := model.GetUserAsset(s.UserId, assetID)
	if err != nil || asset.Type != kind {
		return false
	}
	if asset.TeamId == s.TeamId {
		return true
	}
	// 旧共享主体的个人参考图需仍在当前共享版本可见，不能仅凭历史快照复活已撤销的引用。
	if asset.TeamId != 0 || s.TeamId <= 0 || s.Shared != 1 {
		return false
	}
	active, err := model.GetUserSubject(s.UserId, s.TeamId, s.Id)
	return err == nil && active.UserId == asset.UserId && active.Shared == 1 && subjectReferencesInput(active, asset)
}

// ApplySubjectsToTask 把主体的参考图并入 inputs、描述追加到提示词末尾。
// 返回新的 prompt 与 inputs JSON；主体不可用时忽略。
// versions 为锁定的版本（主体 id → 版本号，API.md 14.2）：锁定且快照存在时按快照内容生成，否则用最新内容。
func ApplySubjectsToTask(userId, teamId int, ids []int, prompt, inputsJSON string, opts SubjectTaskOptions) (string, string, []int) {
	subjects := model.GetSubjectsByIds(userId, teamId, ids)
	// 引用丢失（API.md 17）：主体已删除 / 不可见，或主体参考图的素材没了
	distinct := map[int]bool{}
	for _, id := range ids {
		if id > 0 {
			distinct[id] = true
		}
	}
	missing := len(distinct) - len(subjects)
	defer func() {
		if missing > 0 {
			Track(userId, model.TrackEventRefMissing, map[string]any{"source": "subject", "count": missing})
		}
	}()
	if len(subjects) == 0 {
		return prompt, inputsJSON, nil
	}
	byID := make(map[int]*model.Subject, len(subjects))
	for _, sub := range subjects {
		if v := opts.Versions[sub.Id]; v > 0 && v != sub.Version {
			if snap, err := model.GetSubjectVersion(sub.Id, v); err == nil {
				sub = snap.AsSubject(sub)
			}
		}
		byID[sub.Id] = sub
	}
	var inputs []map[string]any
	if inputsJSON != "" {
		_ = json.Unmarshal([]byte(inputsJSON), &inputs)
	}
	if inputs == nil {
		inputs = []map[string]any{}
	}
	for _, input := range inputs {
		if input["role"] == "voice" || input["role"] == "reference_audio" {
			opts.AllowVoice = nil
			break
		}
	}
	used := []int{}
	extra := []string{}
	// IN 查询结果没有顺序，按用户选中顺序拼图、取音色，重复选择只生效一次。
	voiceID := 0
	for _, id := range ids {
		s := byID[id]
		if s == nil {
			continue
		}
		delete(byID, id)
		// 参考图角色：主体图不能占首帧（旧版视频接口把 image、以及没有首帧时的第一张 reference 当首帧），
		// 用专门的 subject 角色，视频映射成 reference、图片任务当参考图
		role := "subject"
		switch s.Kind {
		case model.SubjectKindCharacter:
			role = "character"
		case model.SubjectKindScene:
			role = "scene"
		}
		refs, desc := subjectAppearance(s, opts.Looks[strconv.Itoa(id)])
		added := 0
		for _, r := range refs {
			if r.AssetId <= 0 || added >= 2 {
				continue
			}
			if !subjectAssetAvailable(s, r.AssetId, model.AssetTypeImage) {
				missing++
				continue
			}
			inputs = append(inputs, map[string]any{"asset_id": r.AssetId, "role": role})
			added++
		}
		if opts.AllowVoice != nil && voiceID == 0 && s.Kind == model.SubjectKindCharacter && s.VoiceAssetId > 0 {
			if subjectAssetAvailable(s, s.VoiceAssetId, model.AssetTypeAudio) {
				voiceID = s.VoiceAssetId
			}
		}
		if desc != "" {
			extra = append(extra, fmt.Sprintf("%s：%s", s.Name, desc))
		}
		used = append(used, s.Id)
	}
	if voiceID > 0 {
		roles := make([]string, 0, len(inputs))
		for _, input := range inputs {
			role, _ := input["role"].(string)
			roles = append(roles, role)
		}
		if opts.AllowVoice(roles) {
			inputs = append(inputs, map[string]any{"asset_id": voiceID, "role": "reference_audio"})
		}
	}
	if len(extra) > 0 {
		prompt = strings.TrimSpace(prompt)
		if prompt != "" {
			prompt += "。"
		}
		prompt += strings.Join(extra, "；")
	}
	b, _ := json.Marshal(inputs)
	return prompt, string(b), used
}

// CanAccessProject 项目可见性（API.md 10.10 / 20）：作者本人，或项目在团队空间（team_id>0）且用户是该团队成员。
// 队友的个人项目不可见。项目不存在与无权访问都返回 false，调用方统一回「项目不存在或无权访问」，不区分两者。
func CanAccessProject(userId, projectId int) (*model.Project, bool) {
	if userId <= 0 || projectId <= 0 {
		return nil, false
	}
	p, err := model.GetProjectById(projectId)
	if err != nil {
		return nil, false
	}
	if p.UserId == userId {
		return p, true
	}
	if p.TeamId <= 0 {
		return nil, false
	}
	if m := membershipOf(userId); m == nil || m.TeamId != p.TeamId {
		return nil, false
	}
	return p, true
}

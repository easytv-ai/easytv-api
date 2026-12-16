package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"easytv-api/common"
	"easytv-api/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type subjectView struct{ Label, Suffix string }

type SubjectViewRequest struct {
	Model          string   `json:"model"`
	Views          []string `json:"views"`
	ExpectedPoints *int     `json:"expected_points"`
	RequestId      string   `json:"request_id"`
}

type SubjectViewQuote struct {
	Model        string         `json:"model"`
	CanReference bool           `json:"can_reference"`
	Options      []string       `json:"options"`
	Views        []string       `json:"views"`
	UnitPoints   int            `json:"unit_points"`
	Points       int            `json:"points"`
	ViewPoints   map[string]int `json:"view_points"`
	// 报价与实际任务共用同一份视图、排序和素材。
	views  []subjectView
	inputs string
}

func selectSubjectViews(kind string, labels []string) ([]subjectView, error) {
	options := subjectViewPrompts[kind]
	if len(options) == 0 {
		return nil, errors.New("无效的主体类型")
	}
	if labels == nil {
		return options[:3], nil
	}
	if len(labels) == 0 || len(labels) > len(options) {
		return nil, errors.New("请选择要生成的参考图")
	}
	// 按固定顺序生成。没有上传图片时，优先用正面或全景作为其他视图的基准图。
	var views []subjectView
	for _, v := range options {
		if slices.Contains(labels, v.Label) {
			views = append(views, v)
		}
	}
	if len(views) != len(labels) {
		return nil, errors.New("参考图角度无效或重复")
	}
	return views, nil
}

func subjectImageInputs(s *model.Subject) (string, error) {
	ids := make([]int, 0, model.MaxSubjectRefs)
	if s.CoverAssetId > 0 {
		ids = append(ids, s.CoverAssetId)
	}
	for _, r := range s.ParseRefs() {
		if r.AssetId > 0 && !slices.Contains(ids, r.AssetId) {
			ids = append(ids, r.AssetId)
		}
	}
	if len(ids) == 0 {
		return "[]", nil
	}
	assets := model.GetUserAssetsByIds(s.UserId, ids)
	var inputs []map[string]any
	for _, id := range ids {
		a := assets[id]
		if a != nil && a.Type == model.AssetTypeImage && a.TeamId == s.TeamId {
			inputs = append(inputs, map[string]any{"asset_id": id, "role": "image"})
			if len(inputs) == 2 {
				break
			}
		}
	}
	if len(inputs) == 0 {
		return "", errors.New("参考图已不可用，请重新选择图片")
	}
	b, _ := json.Marshal(inputs)
	return string(b), nil
}

// QuoteSubjectViews 按实际用图张数报价。没有现成的参考图时，后续视图按一张基准图计价。
func QuoteSubjectViews(s *model.Subject, req SubjectViewRequest) (*SubjectViewQuote, error) {
	views, err := selectSubjectViews(s.Kind, req.Views)
	if err != nil {
		return nil, err
	}
	name, canRef := subjectImageModel(strings.TrimSpace(req.Model))
	if name == "" || FindProvider(model.TaskTypeImage, name) == nil {
		return nil, errors.New("暂无可用的图片模型")
	}
	q := &SubjectViewQuote{Model: name, CanReference: canRef, views: views, inputs: "[]", ViewPoints: map[string]int{}}
	for _, v := range subjectViewPrompts[s.Kind] {
		q.Options = append(q.Options, v.Label)
	}
	if canRef {
		q.inputs, err = subjectImageInputs(s)
		if err != nil {
			return nil, err
		}
	}
	member := IsMemberForPricing(s.UserId, s.TeamId)
	price := func(inputs string) (int, error) {
		unit, _, err := EstimateTaskPointsWithInputs(model.TaskTypeImage, name, `{"count":1}`, inputs, member)
		if err != nil {
			return 0, errors.New("图片模型未定价")
		}
		return unit, nil
	}
	q.UnitPoints, err = price(q.inputs)
	if err != nil {
		return nil, err
	}
	next := q.UnitPoints
	if q.waitForFirst() && len(views) > 1 {
		// 报价只读取 role 的数量，基准图在第一张成功后才有资产 ID。
		next, err = price(`[{"role":"image"}]`)
		if err != nil {
			return nil, err
		}
	}
	for i, v := range views {
		unit := next
		if i == 0 {
			unit = q.UnitPoints
		}
		q.Views = append(q.Views, v.Label)
		q.ViewPoints[v.Label] = unit
		q.Points += unit
	}
	return q, nil
}

func (q *SubjectViewQuote) waitForFirst() bool { return q.CanReference && q.inputs == "[]" }

func (q *SubjectViewQuote) check(s *model.Subject, req SubjectViewRequest) error {
	if q.inputs == "[]" && strings.TrimSpace(s.Look) == "" {
		return errors.New("请先填写外观描述或提供模型可用的参考图")
	}
	if req.ExpectedPoints != nil && (*req.ExpectedPoints != q.Points || req.Model != "" && req.Model != q.Model) {
		return errors.New("模型或积分报价已变化，请重新确认")
	}
	refs := s.ParseRefs()
	n := len(refs)
	for _, v := range q.views {
		if !slices.ContainsFunc(refs, func(r model.SubjectRef) bool { return r.Label == v.Label }) {
			n++
		}
	}
	if n > model.MaxSubjectRefs {
		return errors.New("参考图最多 6 张，请减少生成角度或移除已有图片")
	}
	return nil
}

// reserveSubjectViews 串行化同一个主体的提交。整批任务和预扣一起提交，失败时不会产生部分扣费。
func reserveSubjectViews(s *model.Subject, q *SubjectViewQuote, requestId, provider string, payer int) ([]*model.GenerationTask, error) {
	var tasks []*model.GenerationTask
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		var current model.Subject
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND user_id = ? AND team_id = ?", s.Id, s.UserId, s.TeamId).First(&current).Error; err != nil {
			return err
		}
		s.Generation = current.Generation
		if requestId != "" && current.Generation.RequestId == requestId {
			// 重复请求：调用方返回已登记的任务，禁止再次提交。
			return nil
		}
		if len(current.Generation.TaskIds) > 0 && !current.Generation.Synced {
			return errors.New("已有参考图任务，请等待完成同步")
		}
		if s.Version != current.Version {
			return errors.New("主体已更新，请刷新后重新生成")
		}
		batch := model.SubjectGeneration{RequestId: requestId}
		for i, v := range q.views {
			wait := i > 0 && q.waitForFirst()
			params := `{"count":1}`
			if wait {
				b, _ := json.Marshal(map[string]any{"count": 1, "subject_wait": tasks[0].NodeId, "subject_anchor_id": tasks[0].Id})
				params = string(b)
			}
			t := &model.GenerationTask{
				UserId: s.UserId, TeamId: s.TeamId, TaskNo: model.NewTaskNo(), CreatedAt: common.GetTimestamp(),
				Status: model.TaskStatusPending, Type: model.TaskTypeImage, Provider: provider, Model: q.Model,
				Prompt: subjectPrompt(s.Look, v.Suffix, wait || q.inputs != "[]"), Params: params, Inputs: q.inputs,
				NodeId: fmt.Sprintf("subject-%d-%s", s.Id, v.Label),
			}
			if err := tx.Create(t).Error; err != nil {
				return err
			}
			points := q.ViewPoints[v.Label]
			if err := freezeTaskPointsTx(tx, t, payer, points); err != nil {
				return err
			}
			t.PointsFrozen = points
			tasks = append(tasks, t)
			batch.TaskIds = append(batch.TaskIds, t.Id)
		}
		s.Generation = batch
		return tx.Model(&current).Select("generation").Updates(&model.Subject{Generation: batch}).Error
	})
	return tasks, err
}

// GenerateSubjectViews 仅在整批任务可见后调用模型，避免首张快速完成时遗漏后续任务。
func GenerateSubjectViews(s *model.Subject, req SubjectViewRequest) ([]*model.GenerationTask, error) {
	if len(req.RequestId) > 100 {
		return nil, errors.New("无效的请求编号")
	}
	if req.RequestId != "" && req.RequestId == s.Generation.RequestId {
		return SubjectGenerationTasks(s)
	}
	q, err := QuoteSubjectViews(s, req)
	if err != nil {
		return nil, err
	}
	if err := q.check(s, req); err != nil {
		return nil, err
	}
	if err := CanUseTeamPool(s.UserId, s.TeamId); err != nil {
		return nil, err
	}
	payer, err := PayerForTeam(s.UserId, s.TeamId)
	if err != nil {
		return nil, err
	}
	provider := FindProvider(model.TaskTypeImage, q.Model)
	if provider == nil {
		return nil, errors.New("暂无可用的图片模型")
	}
	tasks, err := reserveSubjectViews(s, q, req.RequestId, provider.Name(), payer)
	if err != nil {
		return nil, err
	}
	if len(tasks) == 0 {
		return SubjectGenerationTasks(s)
	}
	for i, task := range tasks {
		if i > 0 && q.waitForFirst() {
			break
		}
		if err := provider.Submit(task); err != nil {
			_ = FailTask(task.Id, err.Error())
		}
	}
	Track(s.UserId, "subject_generate", map[string]any{"subject_id": s.Id, "tasks": len(tasks)})
	return tasks, nil
}

// SubjectGenerationTasks 只读服务端登记的本批任务，不按可重复的 node_id 关联历史结果。
func SubjectGenerationTasks(s *model.Subject) ([]*model.GenerationTask, error) {
	ids := s.Generation.TaskIds
	if len(ids) == 0 {
		return nil, nil
	}
	var tasks []*model.GenerationTask
	err := model.DB.Where("user_id = ? AND team_id = ? AND id IN ?", s.UserId, s.TeamId, ids).Order("id asc").Find(&tasks).Error
	if err != nil {
		return nil, err
	}
	if len(tasks) != len(ids) {
		return nil, errors.New("未找到完整的参考图任务")
	}
	return tasks, nil
}

func mergeSubjectViews(s *model.Subject, tasks []*model.GenerationTask) ([]model.SubjectRef, error) {
	prefix := fmt.Sprintf("subject-%d-", s.Id)
	refs := s.ParseRefs()
	for _, t := range tasks {
		switch t.Status {
		case model.TaskStatusFailed, model.TaskStatusCancelled:
			continue
		case model.TaskStatusSucceeded:
		default:
			return nil, errors.New("参考图还在生成中")
		}
		if t.ResultAssetId <= 0 || !strings.HasPrefix(t.NodeId, prefix) {
			continue
		}
		label := strings.TrimPrefix(t.NodeId, prefix)
		next := model.SubjectRef{AssetId: t.ResultAssetId, Url: t.ResultUrl, Label: label}
		if i := slices.IndexFunc(refs, func(r model.SubjectRef) bool { return r.Label == label }); i >= 0 {
			refs[i] = next
		} else {
			refs = append(refs, next)
		}
	}
	return refs, nil
}

func SyncSubjectRefs(s *model.Subject, taskIds []int) error {
	if taskIds != nil && !slices.Equal(taskIds, s.Generation.TaskIds) {
		return errors.New("参考图任务已更新，请刷新")
	}
	if s.Generation.Synced || len(s.Generation.TaskIds) == 0 {
		return nil
	}
	tasks, err := SubjectGenerationTasks(s)
	if err != nil {
		return errors.New("查询参考图任务失败")
	}
	refs, err := mergeSubjectViews(s, tasks)
	if err != nil {
		return err
	}
	if err := s.FinishSubjectGeneration(refs); err != nil {
		return errors.New("参考图写回失败，请刷新后重试")
	}
	return nil
}

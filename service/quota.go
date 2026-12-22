package service

import (
	"fmt"

	"easytv-api/common"
	"easytv-api/model"
)

// 个人并发按本人计算，团队按付费主体的套餐并发和席位共享。
// Quota 生效的额度。
type Quota struct {
	PlanName   string `json:"plan_name"`
	Edition    string `json:"edition"`
	Seats      int    `json:"seats"`
	IsMember   bool   `json:"is_member"`
	Concurrent int    `json:"concurrent"`
	// Scope self / team：用量按哪一组用户统计
	Scope   string `json:"scope"`
	userIds []int
}

// Usage 当前用量。
type Usage struct {
	ActiveTasks int64 `json:"active_tasks"`
}

func freeQuota(userId int) Quota {
	return Quota{
		PlanName:   "",
		Edition:    "free",
		Seats:      1,
		Concurrent: common.GetEnvOrDefault("FREE_CONCURRENT", 1),
		Scope:      "self",
		userIds:    []int{userId},
	}
}

// quotaPayer 额度的付费主体：个人空间是本人，团队空间是团队 owner（团队不存在时退回本人）。
func quotaPayer(userId, teamId int) int {
	if owner := TeamOwnerOf(teamId); owner > 0 {
		return owner
	}
	return userId
}

// QuotaFor 计算用户在 teamId 空间里的生效额度（0 个人空间）。
func QuotaFor(userId, teamId int) Quota {
	payer := quotaPayer(userId, teamId)
	ms := model.GetActiveMembership(payer)
	if ms == nil {
		return freeQuota(userId)
	}
	plan, err := model.GetMembershipPlanById(ms.PlanId)
	if err != nil {
		plan, err = model.GetMembershipPlanByCode(ms.PlanCode)
	}
	q := Quota{
		PlanName: ms.PlanName,
		Edition:  ms.Edition,
		Seats:    ms.Seats,
		IsMember: true,
		Scope:    "self",
		userIds:  []int{userId},
	}
	concurrent := 1
	if err == nil && plan != nil {
		concurrent = plan.Concurrent
	}
	if q.Seats <= 0 {
		q.Seats = 1
	}
	if ms.Edition == model.EditionTeam {
		q.Scope = "team"
		q.userIds = teamUserIds(payer, userId)
		q.Concurrent = concurrent * q.Seats
	} else {
		q.Concurrent = concurrent
	}
	if q.Concurrent <= 0 {
		q.Concurrent = 1
	}
	return q
}

// teamUserIds 团队全部成员（含 owner）；查不到时退化为本人。
func teamUserIds(ownerId, fallback int) []int {
	m, err := model.GetTeamMembership(ownerId)
	if err != nil {
		return []int{fallback}
	}
	members, err := model.GetTeamMembers(m.TeamId)
	if err != nil || len(members) == 0 {
		return []int{fallback}
	}
	ids := make([]int, 0, len(members)+1)
	seen := map[int]bool{}
	for _, mem := range members {
		if !seen[mem.UserId] {
			seen[mem.UserId] = true
			ids = append(ids, mem.UserId)
		}
	}
	if !seen[ownerId] {
		ids = append(ids, ownerId)
	}
	return ids
}

// UsageFor 按额度范围统计用量。
func UsageFor(q Quota) Usage {
	return Usage{
		ActiveTasks: model.CountActiveTasks(q.userIds),
	}
}

// UserIds 额度覆盖的用户（团队用量页用）。
func (q Quota) UserIds() []int { return q.userIds }

// ErrConcurrencyFull 并发已满。调用方要能和「真的失败」区分开：
// 成片向导会整层提交，撞上限属于正常排队，前端应该等空位再重试而不是标失败。
type ErrConcurrencyFull struct {
	Limit int
	Used  int
	Team  bool
}

func (e *ErrConcurrencyFull) Error() string {
	if e.Team {
		return fmt.Sprintf("团队并发已达上限（%d 路），请等待进行中的任务完成或增加席位", e.Limit)
	}
	return fmt.Sprintf("并发已达上限（%d 路），请等待进行中的任务完成或升级套餐", e.Limit)
}

// CheckConcurrency 创建任务前校验并发路数；满了返回 *ErrConcurrencyFull。
func CheckConcurrency(userId, teamId int) error {
	q := QuotaFor(userId, teamId)
	used := model.CountActiveTasks(q.userIds)
	if used >= int64(q.Concurrent) {
		return &ErrConcurrencyFull{Limit: q.Concurrent, Used: int(used), Team: q.Scope == "team"}
	}
	return nil
}

// FormatBytes 人类可读大小。
func FormatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// UsageView GET /user/usage 响应（按请求空间）。
func UsageView(userId, teamId int) map[string]any {
	q := QuotaFor(userId, teamId)
	u := UsageFor(q)
	return map[string]any{
		"plan": map[string]any{
			"name":      q.PlanName,
			"edition":   q.Edition,
			"seats":     q.Seats,
			"is_member": q.IsMember,
			"scope":     q.Scope,
		},
		"concurrent": map[string]any{"used": u.ActiveTasks, "limit": q.Concurrent},
	}
}

// TeamUsageView GET /user/team/usage：成员维度近 30 天用量。团队管理接口，不看请求空间，按用户所在团队统计。
func TeamUsageView(userId int) map[string]any {
	teamId := TeamIdOf(userId)
	if teamId == 0 {
		return nil
	}
	q := QuotaFor(userId, teamId)
	if q.Scope != "team" {
		return nil
	}
	rows := model.MemberUsage(q.userIds, common.GetTimestamp()-30*86400)
	names := model.GetUserNicknames(q.userIds)
	roles := map[int]string{}
	if members, err := model.GetTeamMembers(teamId); err == nil {
		for _, mem := range members {
			roles[mem.UserId] = mem.Role
		}
	}
	var totalTasks, totalPoints, totalActive int64
	items := make([]map[string]any, 0, len(q.userIds))
	for _, uid := range q.userIds {
		r := rows[uid]
		totalTasks += r.Tasks30d
		totalPoints += r.Points30d
		totalActive += r.ActiveTasks
		items = append(items, map[string]any{
			"user_id":      uid,
			"nickname":     names[uid],
			"role":         roles[uid],
			"tasks_30d":    r.Tasks30d,
			"points_30d":   r.Points30d,
			"active_tasks": r.ActiveTasks,
		})
	}
	return map[string]any{
		"members": items,
		"totals": map[string]any{
			"tasks_30d":    totalTasks,
			"points_30d":   totalPoints,
			"active_tasks": totalActive,
		},
		"concurrent":   map[string]any{"used": totalActive, "limit": q.Concurrent},
		"pool_balance": model.GetPointsBalance(nil, quotaPayer(userId, teamId)),
	}
}

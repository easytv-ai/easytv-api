package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"easytv-api/common"

	"gorm.io/gorm"
)

// Skill 给 Agent 的技能手册：名称、何时使用、Markdown 指令、示例视频。
// 官方由运营后台维护，用户也可以建私有技能。
type Skill struct {
	DraftVersionId     int    `json:"-" gorm:"default:null"`
	PendingVersionId   int    `json:"pending_version_id,omitempty" gorm:"default:null"`
	PublishedVersionId int    `json:"published_version_id,omitempty" gorm:"default:null"`
	IsPublished        bool   `json:"is_published" gorm:"-"`
	HasDraft           bool   `json:"has_draft" gorm:"-"`
	CoverAssetId       int    `json:"-" gorm:"default:null;index"`
	VideoAssetId       int    `json:"-" gorm:"default:null;index"`
	Id                 int    `json:"id" gorm:"comment:技能ID"`
	UserId             int    `json:"user_id" gorm:"index;default:0;comment:0 官方；>0 用户私有 Skill"`
	Title              string `json:"title" gorm:"type:varchar(100);comment:名称"`
	Slug               string `json:"slug" gorm:"type:varchar(100);default:'';index;comment:路径标识"`
	Description        string `json:"description" gorm:"type:varchar(500);default:'';comment:技能简介：何时使用、输入和产出"`
	AuthorName         string `json:"author_name" gorm:"type:varchar(100);default:'';comment:作者展示名"`
	Category           string `json:"category" gorm:"type:varchar(50);default:'';index;comment:分类（专业影视/商业广告/…）"`
	CoverUrl           string `json:"cover_url" gorm:"type:varchar(1000);default:'';comment:封面"`
	VideoUrl           string `json:"video_url" gorm:"type:varchar(1000);default:'';comment:示例视频"`
	Scene              string `json:"scene" gorm:"type:varchar(200);default:'';comment:适用场景"`
	Howto              string `json:"howto" gorm:"type:varchar(500);default:'';comment:输入说明"`
	Output             string `json:"output" gorm:"type:varchar(500);default:'';comment:产出说明"`
	// Example 试一试预填的用户口吻例句，可含 [[槽名:默认值]]。旧数据留空，不把 guide 当例句。
	Example string `json:"example" gorm:"type:mediumtext;comment:试一试预填的用户例句，可含 [[槽:默认]]"`
	// ExampleAssets 示例图 JSON；列表也返回。View 给前端数组，空为 []。
	ExampleAssets     string          `json:"-" gorm:"type:text;comment:示例图 JSON [{id,url,name}]，最多5张"`
	ExampleAssetsView json.RawMessage `json:"example_assets" gorm:"-"`
	Prompt            string          `json:"prompt" gorm:"type:text;comment:旧提示词模板，可空；{{prompt}} 为用户需求占位"`
	// Guide 技能正文。只有文本任务会注入，图片 / 视频的提示词直接进模型。
	Guide        string `json:"guide" gorm:"type:mediumtext;comment:技能指令 Markdown，文本任务作为前置指令注入"`
	OutputFormat string `json:"output_format" gorm:"type:mediumtext;comment:旧的输出格式，随技能指令一起注入"`
	Uses         int    `json:"uses" gorm:"default:0;comment:使用次数"`
	Stars        int    `json:"stars" gorm:"default:0;comment:收藏数"`
	SortOrder    int    `json:"sort_order" gorm:"default:0;index;comment:排序，越大越前"`
	Status       int    `json:"status" gorm:"index;default:1;comment:1=已上架 2=已下架"`
	Graph        string `json:"-" gorm:"type:longtext;comment:画布模板 JSON（从画布存为 Skill 时写入，已去掉任务与资产 ID）"`
	GraphNodes   int    `json:"graph_nodes" gorm:"default:0;comment:画布模板节点数，0 表示只有提示词"`
	// 团队共享（API.md 10.10）：shared=1 时 team_id 为作者当时所在团队
	TeamId int `json:"team_id" gorm:"index;default:0;comment:共享给哪个团队"`
	Shared int `json:"shared" gorm:"default:0;comment:1=共享给团队"`
	// 上架审核与分成；官方技能 review_status 恒为 2
	ReviewStatus int `json:"review_status" gorm:"index;default:0;comment:0 私有 1 待审 2 已上架 3 驳回"`
	// 独立于秒级时间戳和使用次数。旧数据 NULL 按第 0 次修改处理，不回填。
	ReviewRevision int64          `json:"-" gorm:"type:bigint"`
	ReviewToken    string         `json:"review_token,omitempty" gorm:"-"`
	ReviewRemark   string         `json:"review_remark" gorm:"type:varchar(255);default:''"`
	SubmittedAt    int64          `json:"submitted_at" gorm:"bigint;default:0"`
	PublishedAt    int64          `json:"published_at" gorm:"bigint;default:0"`
	RevenueShare   float64        `json:"revenue_share" gorm:"type:decimal(4,2);default:0;comment:作者分成比例，0 用全局 GrowthSkillAuthorShare"`
	CallsTotal     int            `json:"calls_total" gorm:"default:0;comment:被调用产生分成的次数"`
	RevenueTotal   int            `json:"revenue_total" gorm:"default:0;comment:累计分成积分"`
	CreatedAt      int64          `json:"created_at" gorm:"bigint;comment:创建时间（Unix 秒）"`
	UpdatedAt      int64          `json:"updated_at" gorm:"bigint;comment:更新时间（Unix 秒）"`
	DeletedAt      gorm.DeletedAt `json:"deleted_at" gorm:"index;comment:删除时间"`

	// Favorited 当前登录用户是否已收藏（非表字段）
	Favorited bool `json:"favorited" gorm:"-"`
	// GraphView 详情接口附带的画布模板（列表不返回）
	GraphView json.RawMessage `json:"graph,omitempty" gorm:"-"`
	// AuthorNickname 后台审核列表附带（非表字段）
	AuthorNickname string `json:"author_nickname,omitempty" gorm:"-"`
	// TeamShared 该行是团队成员共享给我的（非表字段）：前端据此隐藏编辑与删除
	TeamShared bool `json:"team_shared,omitempty" gorm:"-"`
}

// AttachSkillAuthors 填充用户技能的作者昵称。
func AttachSkillAuthors(list []*Skill) {
	ids := []int{}
	for _, s := range list {
		if s.UserId > 0 {
			ids = append(ids, s.UserId)
		}
	}
	if len(ids) == 0 {
		return
	}
	names := GetUserNicknames(ids)
	for _, s := range list {
		if s.UserId > 0 {
			s.AuthorNickname = names[s.UserId]
		}
	}
}

const (
	SkillReviewPrivate   = 0
	SkillReviewPending   = 1
	SkillReviewPublished = 2
	SkillReviewRejected  = 3
)

// PublicVisible 官方技能或已上架的用户技能。
func (s *Skill) PublicVisible() bool {
	return s.Status == SkillStatusOn && (s.UserId == SkillUserOfficial || s.ReviewStatus == SkillReviewPublished || s.PublishedVersionId > 0)
}

func (s *Skill) Editable() bool {
	// 老后台通用下架只改 status，可能遗留 review_status=2。已下架且无线上版本按私有处理。
	return s.PublishedVersionId == 0 && (s.ReviewStatus == SkillReviewPrivate || s.ReviewStatus == SkillReviewRejected ||
		(s.Status == SkillStatusOff && s.ReviewStatus == SkillReviewPublished))
}

// SubmissionToken 标识管理员实际看到的那一批内容。同一秒撤回再提交也必须变更。
func (s *Skill) SubmissionToken() string {
	if s.PendingVersionId > 0 {
		return fmt.Sprintf("%d.v%d.%d", s.Id, s.PendingVersionId, s.SubmittedAt)
	}
	return fmt.Sprintf("%d.%d.%d", s.Id, s.ReviewRevision, s.SubmittedAt)
}

// TransitionSkillReview 提交、撤回和审核共用一次条件写入。审核人读取后发生过的
// 编辑、改状态或重新提交均使该次操作失效。审核通知只能在写入成功后发送。
func TransitionSkillReview(s *Skill, fields map[string]any) error {
	return transitionSkillReview(DB, s, fields)
}

func transitionSkillReview(tx *gorm.DB, s *Skill, fields map[string]any) error {
	fields["updated_at"] = common.GetTimestamp()
	fields["review_revision"] = s.ReviewRevision + 1
	return updateOne(tx.Model(&Skill{}).
		Where("id = ? AND user_id = ? AND status = ? AND review_status = ? AND COALESCE(review_revision, 0) = ?",
			s.Id, s.UserId, s.Status, s.ReviewStatus, s.ReviewRevision), fields)
}

// IncreaseSkillRevenue 分成入账后累加调用数与收益。
func IncreaseSkillRevenue(id, points int) {
	DB.Model(&Skill{}).Where("id = ?", id).Updates(map[string]any{
		"calls_total":   gorm.Expr("calls_total + 1"),
		"revenue_total": gorm.Expr("revenue_total + ?", points),
	})
}

// WithGraph 详情接口把画布模板放进响应。
func (s *Skill) WithGraph() *Skill {
	if s.Graph != "" {
		s.GraphView = json.RawMessage(s.Graph)
	}
	return s
}

func (Skill) TableName() string { return "skill" }

// SkillExampleAsset 试一试示例图。官方技能可以只有 url。
// JSON 输出 id；写入同时认 id 与 asset_id。
type SkillExampleAsset struct {
	Id   int    `json:"id"`
	URL  string `json:"url"`
	Name string `json:"name"`
}

func (a *SkillExampleAsset) UnmarshalJSON(b []byte) error {
	var raw struct {
		Id      int    `json:"id"`
		AssetId int    `json:"asset_id"`
		URL     string `json:"url"`
		Name    string `json:"name"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	id := raw.Id
	if id == 0 {
		id = raw.AssetId
	}
	a.Id, a.URL, a.Name = id, raw.URL, raw.Name
	return nil
}

func (s *Skill) AfterFind(*gorm.DB) error {
	s.attachExampleAssets()
	return nil
}

func (s *Skill) AfterCreate(*gorm.DB) error {
	s.attachExampleAssets()
	return nil
}

func (s *Skill) attachExampleAssets() {
	raw := strings.TrimSpace(s.ExampleAssets)
	if raw == "" || raw == "null" || !json.Valid([]byte(raw)) {
		s.ExampleAssetsView = json.RawMessage("[]")
		return
	}
	var items []SkillExampleAsset
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		s.ExampleAssetsView = json.RawMessage("[]")
		return
	}
	b, err := json.Marshal(items)
	if err != nil {
		s.ExampleAssetsView = json.RawMessage("[]")
		return
	}
	s.ExampleAssetsView = b
}

const (
	SkillStatusOn  = 1
	SkillStatusOff = 2

	// SkillUserOfficial 官方 Skill 的所有者标识：0 官方；>0 用户私有
	SkillUserOfficial = 0
	// SkillUserAllPrivate SkillFilter.UserId 过滤哨兵：取所有用户私有（user_id > 0）
	SkillUserAllPrivate = -1
)

// Insert 创建技能。
func (s *Skill) Insert() error {
	now := common.GetTimestamp()
	s.CreatedAt = now
	s.UpdatedAt = now
	if s.Status == 0 {
		s.Status = SkillStatusOn
	}
	if s.UserId > 0 && s.Shared == 1 {
		return DB.Transaction(func(tx *gorm.DB) error {
			if _, err := LockTeamMembership(tx, s.TeamId, s.UserId); err != nil {
				return err
			}
			return tx.Create(s).Error
		})
	}
	return DB.Create(s).Error
}

// GetSkillById 按 ID 查询。
func GetSkillById(id int) (*Skill, error) {
	s := &Skill{}
	if err := DB.Where("id = ?", id).First(s).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s, nil
}

// SkillFilter 技能列表过滤条件。
type SkillFilter struct {
	// ReviewStatus 按审核状态过滤；PublicVisible 只取官方或已上架的用户技能
	ReviewStatus  *int
	PublicVisible bool
	Category      string
	Keyword       string
	Status        *int
	// UserId 非 nil 时按所有者过滤：0 只取官方；-1 取所有用户私有（user_id > 0）；正数只取该用户的私有 Skill
	UserId *int
	// TeamId > 0 且 UserId 为正数时，额外取该团队里其他成员共享的技能（API.md 10.10）
	TeamId int
}

// GetSkills 技能列表；公开接口传 Status=1。
func GetSkills(filter SkillFilter, pageInfo *common.PageInfo) (list []*Skill, total int64, err error) {
	query := DB.Model(&Skill{})
	if filter.Status != nil && !filter.PublicVisible {
		query = query.Where("status = ?", *filter.Status)
	}
	if filter.UserId != nil {
		switch {
		case *filter.UserId == SkillUserAllPrivate:
			query = query.Where("user_id > 0")
		case filter.TeamId > 0 && *filter.UserId > 0:
			// 分享者和接收者均须仍在该团队，兼容旧版退团时未清空的 shared 标记。
			query = query.Where("(user_id = ? OR (shared = 1 AND team_id = ? AND EXISTS (SELECT 1 FROM team_member m WHERE m.team_id = skill.team_id AND m.user_id = skill.user_id)))",
				*filter.UserId, filter.TeamId)
		default:
			query = query.Where("user_id = ?", *filter.UserId)
		}
	}
	if filter.ReviewStatus != nil {
		query = query.Where("review_status = ?", *filter.ReviewStatus)
	}
	if filter.PublicVisible {
		query = query.Where(publicSkillSQL, SkillStatusOn, SkillReviewPublished)
	}
	category, title, description := "category", "title", "description"
	if !filter.PublicVisible && (filter.Category != "" || filter.Keyword != "") {
		// 先按页面实际展示的版本筛选，再做总数和分页。团队用户不能搜索到作者的草稿。
		join := "LEFT JOIN (SELECT id AS v_id, skill_id AS v_skill, user_id AS v_user, category AS v_category, title AS v_title, description AS v_description FROM skill_version) AS v ON v_skill = skill.id AND v_user = skill.user_id AND "
		if filter.UserId != nil && *filter.UserId > 0 {
			query = query.Joins(join+"v_id = draft_version_id AND skill.user_id = ?", *filter.UserId)
		} else {
			query = query.Joins(join+"v_id = pending_version_id AND review_status = ?", SkillReviewPending)
		}
		category, title, description = "COALESCE(v_category,category)", "COALESCE(v_title,title)", "COALESCE(v_description,description)"
	}
	if filter.Category != "" {
		query = query.Where(category+" = ?", filter.Category)
	}
	if filter.Keyword != "" {
		like := "%" + filter.Keyword + "%"
		query = query.Where("("+title+" LIKE ? OR "+description+" LIKE ? OR author_name LIKE ?)", like, like, like)
	}
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = query.Order("sort_order desc, id desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	if err == nil {
		switch {
		case filter.PublicVisible:
			for _, s := range list {
				s.PublicView()
			}
		case filter.UserId != nil && *filter.UserId > 0:
			err = AttachSkillVersions(list, *filter.UserId)
		default:
			err = AttachSkillVersions(list, 0)
		}
	}
	return list, total, err
}

// UpdateSkillFields 更新字段。
func UpdateSkillFields(id int, fields map[string]any) error {
	fields["updated_at"] = common.GetTimestamp()
	result := DB.Model(&Skill{}).Where("id = ?", id).Updates(fields)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteSkill 软删除。
func DeleteSkill(id int) error {
	result := DB.Where("id = ?", id).Delete(&Skill{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// IncreaseSkillUses 使用次数 +1。
func IncreaseSkillUses(id int) {
	DB.Model(&Skill{}).Where("id = ?", id).Update("uses", gorm.Expr("uses + 1"))
}

// GetUserSkill 用户私有 Skill。
func GetUserSkill(userId, id int) (*Skill, error) {
	s := &Skill{}
	if err := DB.Where("id = ? AND user_id = ?", id, userId).First(s).Error; err != nil {
		return nil, wrapNotFound(err)
	}
	return s, nil
}

// UpdateUserSkillFields 用户更新自己的 Skill。
func UpdateUserSkillFields(userId, id int, fields map[string]any) error {
	fields["updated_at"] = common.GetTimestamp()
	fields["review_revision"] = gorm.Expr("COALESCE(review_revision, 0) + 1")
	return updateOne(editableUserSkill(userId, id), fields)
}

// DeleteUserSkill 用户删除自己的 Skill（软删）。
func DeleteUserSkill(userId, id int) error {
	return deleteOne(editableUserSkill(userId, id), &Skill{})
}

func editableUserSkill(userId, id int) *gorm.DB {
	return DB.Model(&Skill{}).Where("id = ? AND user_id = ? AND (review_status IN ? OR (status = ? AND review_status = ?)) AND COALESCE(published_version_id, 0) = 0",
		id, userId, []int{SkillReviewPrivate, SkillReviewRejected}, SkillStatusOff, SkillReviewPublished)
}

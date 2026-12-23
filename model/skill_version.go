package model

import (
	"easytv-api/common"
	"gorm.io/gorm"
)

// 线上内容保留在 skill 主行，兼容列表、搜索、收藏及任务执行的历史读路径。
// 保护期间每次草稿保存与每次送审都新建不可变版本。只有审核通过才会替换线上内容。
const publicSkillSQL = "status = ? AND (user_id = 0 OR review_status = ? OR published_version_id > 0)"

type SkillVersion struct {
	Id            int
	SkillId       int    `gorm:"index"`
	UserId        int    `gorm:"index"`
	Kind          string `gorm:"type:varchar(16)"`
	Title         string `gorm:"type:varchar(100)"`
	Category      string `gorm:"type:varchar(50)"`
	Description   string `gorm:"type:varchar(500)"`
	CoverAssetId  int
	VideoAssetId  int
	CoverUrl      string `gorm:"type:varchar(1000)"`
	VideoUrl      string `gorm:"type:varchar(1000)"`
	Scene         string `gorm:"type:varchar(200)"`
	Howto         string `gorm:"type:varchar(500)"`
	Output        string `gorm:"type:varchar(500)"`
	Example       string `gorm:"type:mediumtext"`
	ExampleAssets string `gorm:"type:text"`
	Prompt        string `gorm:"type:text"`
	Guide         string `gorm:"type:mediumtext"`
	OutputFormat  string `gorm:"type:mediumtext"`
	Graph         string `gorm:"type:longtext"`
	GraphNodes    int
	CreatedAt     int64
}

func (SkillVersion) TableName() string { return "skill_version" }

func skillVersion(s *Skill, kind string, changes map[string]any) *SkillVersion {
	text := func(key, fallback string) string {
		if v, ok := changes[key].(string); ok {
			return v
		}
		return fallback
	}
	number := func(key string, fallback int) int {
		if v, ok := changes[key].(int); ok {
			return v
		}
		return fallback
	}
	return &SkillVersion{
		SkillId: s.Id, UserId: s.UserId, Kind: kind, CreatedAt: common.GetTimestamp(),
		Title: text("title", s.Title), Category: text("category", s.Category), Description: text("description", s.Description),
		CoverAssetId: number("cover_asset_id", s.CoverAssetId), VideoAssetId: number("video_asset_id", s.VideoAssetId),
		CoverUrl: text("cover_url", s.CoverUrl), VideoUrl: text("video_url", s.VideoUrl),
		Scene: text("scene", s.Scene), Howto: text("howto", s.Howto), Output: text("output", s.Output),
		Example: text("example", s.Example), ExampleAssets: text("example_assets", s.ExampleAssets),
		Prompt: text("prompt", s.Prompt), Guide: text("guide", s.Guide), OutputFormat: text("output_format", s.OutputFormat),
		Graph: text("graph", s.Graph), GraphNodes: number("graph_nodes", s.GraphNodes),
	}
}

func (v *SkillVersion) apply(s *Skill) {
	s.Title, s.Category, s.Description = v.Title, v.Category, v.Description
	s.CoverAssetId, s.VideoAssetId, s.CoverUrl, s.VideoUrl = v.CoverAssetId, v.VideoAssetId, v.CoverUrl, v.VideoUrl
	s.Scene, s.Howto, s.Output = v.Scene, v.Howto, v.Output
	s.Example, s.ExampleAssets = v.Example, v.ExampleAssets
	s.Prompt, s.Guide, s.OutputFormat = v.Prompt, v.Guide, v.OutputFormat
	s.Graph, s.GraphNodes, s.GraphView = v.Graph, v.GraphNodes, nil
	s.attachExampleAssets()
}

func (v *SkillVersion) publishInto(fields map[string]any) {
	fields["title"], fields["category"], fields["description"] = v.Title, v.Category, v.Description
	fields["cover_asset_id"], fields["video_asset_id"] = v.CoverAssetId, v.VideoAssetId
	fields["cover_url"], fields["video_url"] = v.CoverUrl, v.VideoUrl
	fields["scene"], fields["howto"], fields["output"] = v.Scene, v.Howto, v.Output
	fields["example"], fields["example_assets"] = v.Example, v.ExampleAssets
	fields["prompt"], fields["guide"], fields["output_format"] = v.Prompt, v.Guide, v.OutputFormat
	fields["graph"], fields["graph_nodes"] = v.Graph, v.GraphNodes
}

// PublicView 不向广场、榜单和收藏返回未公开的审核信息。
func (s *Skill) PublicView() {
	s.IsPublished = s.PublicVisible()
	if s.UserId > 0 {
		s.ReviewStatus = SkillReviewPrivate
		if s.IsPublished {
			s.ReviewStatus = SkillReviewPublished
		}
		s.SubmittedAt, s.PendingVersionId, s.DraftVersionId = 0, 0, 0
		s.HasDraft, s.ReviewRemark, s.ReviewToken = false, "", ""
	}
}

// AttachSkillVersions 只有作者可见草稿，管理员只看送审内容；团队成员只看共享主行。
// 必须同时匹配版本、技能及作者，找不到时拒绝回退至其他版本。
func AttachSkillVersions(list []*Skill, viewerId int) error {
	selected := map[int]*Skill{}
	ids := make([]int, 0, len(list))
	for _, s := range list {
		s.IsPublished = s.PublicVisible()
		if s.UserId == 0 {
			continue
		}
		var id int
		switch {
		case viewerId == s.UserId:
			s.HasDraft = s.DraftVersionId > 0 && s.DraftVersionId != s.PendingVersionId
			id = s.DraftVersionId
		case viewerId == 0 && s.ReviewStatus == SkillReviewPending:
			id = s.PendingVersionId
		case viewerId != 0:
			s.PublicView()
		}
		if id > 0 {
			selected[id] = s
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var versions []SkillVersion
	if err := DB.Where("id IN ?", ids).Find(&versions).Error; err != nil {
		return err
	}
	if len(versions) != len(ids) {
		return ErrNotFound
	}
	for i := range versions {
		v := &versions[i]
		s := selected[v.Id]
		if s == nil || v.SkillId != s.Id || v.UserId != s.UserId ||
			(viewerId == 0 && v.Kind != "submitted") {
			return ErrNotFound
		}
		v.apply(s)
	}
	return nil
}

// SaveSkillDraft 使用作者实际编辑的版本做底稿，旧页面提交不能跨越审核状态变更。
func SaveSkillDraft(s *Skill, changes map[string]any) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		if changes["shared"] == 1 {
			teamId, _ := changes["team_id"].(int)
			if _, err := LockTeamMembership(tx, teamId, s.UserId); err != nil {
				return err
			}
		}
		if s.Editable() && s.DraftVersionId == 0 {
			return transitionSkillReview(tx, s, changes)
		}
		v := skillVersion(s, "draft", changes)
		if err := tx.Create(v).Error; err != nil {
			return err
		}
		fields := map[string]any{"draft_version_id": v.Id}
		// 共享控制是原技能的访问设置，不将草稿内容公开给团队。
		for _, key := range []string{"shared", "team_id"} {
			if value, ok := changes[key]; ok {
				fields[key] = value
			}
		}
		return transitionSkillReview(tx, s, fields)
	})
}

// SubmitSkillVersion 原线上版与新审核批次在同一事务固定。兼容旧版已上架但无版本号的主行。
func SubmitSkillVersion(current, candidate *Skill) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		fields := map[string]any{"review_status": SkillReviewPending, "review_remark": "", "submitted_at": common.GetTimestamp()}
		if current.PublicVisible() && current.PublishedVersionId == 0 {
			previous := skillVersion(current, "legacy", nil)
			if err := tx.Create(previous).Error; err != nil {
				return err
			}
			fields["published_version_id"] = previous.Id
		}
		v := skillVersion(candidate, "submitted", nil)
		if err := tx.Create(v).Error; err != nil {
			return err
		}
		fields["pending_version_id"], fields["draft_version_id"] = v.Id, v.Id
		return transitionSkillReview(tx, current, fields)
	})
}

// ApproveSkillVersion 仅复制管理员看到的送审版。审批期间另存的更新草稿保留。
func ApproveSkillVersion(s *Skill, fields map[string]any) error {
	if s.ReviewStatus != SkillReviewPending {
		return ErrNotFound
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		v := skillVersion(s, "submitted", nil)
		id := s.PendingVersionId
		if id == 0 {
			// 老待审记录在实际通过时补一份固定版本。
			if err := tx.Create(v).Error; err != nil {
				return err
			}
			id = v.Id
		}
		v.publishInto(fields)
		fields["published_version_id"], fields["pending_version_id"] = id, nil
		if s.DraftVersionId == s.PendingVersionId {
			fields["draft_version_id"] = nil
		}
		return transitionSkillReview(tx, s, fields)
	})
}

// CloseSkillReview 驳回或撤审不影响上一线上版。明确下架则同时撤销待审。
// 仅未共享的私有主行可还原最新草稿。团队仍读取原共享主行，作者通过草稿指针继续编辑。
func CloseSkillReview(s *Skill, fields map[string]any, unpublish bool) error {
	if s.PendingVersionId > 0 {
		fields["pending_version_id"] = nil
	}
	if unpublish {
		fields["published_version_id"] = nil
		fields["review_status"] = SkillReviewPrivate
	} else if s.PublishedVersionId > 0 && fields["review_status"] == SkillReviewPrivate {
		fields["review_status"] = SkillReviewPublished
	}
	if (unpublish || s.PublishedVersionId == 0) && s.DraftVersionId > 0 && s.Shared != 1 {
		var draft SkillVersion
		err := DB.Where("id = ? AND skill_id = ? AND user_id = ?", s.DraftVersionId, s.Id, s.UserId).First(&draft).Error
		if err != nil {
			return wrapNotFound(err)
		}
		draft.publishInto(fields)
		fields["draft_version_id"] = nil
	}
	return TransitionSkillReview(s, fields)
}

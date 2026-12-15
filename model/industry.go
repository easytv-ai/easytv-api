package model

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Industry 是首页的一组创作入口。分类按现有业务的名称关联，手选技能按 ID 顺序优先展示。
type Industry struct {
	SkillNames    map[int]string `json:"skill_names,omitempty" gorm:"-"`
	Id            int            `json:"id" gorm:"primaryKey"`
	Name          string         `json:"name" gorm:"type:varchar(30);uniqueIndex"`
	Title         string         `json:"title" gorm:"type:varchar(80)"`
	Icon          string         `json:"icon" gorm:"type:varchar(24)"`
	Background    string         `json:"background" gorm:"type:varchar(1000)"`
	InputKind     string         `json:"input_kind" gorm:"type:varchar(12)"`
	Placeholder   string         `json:"placeholder" gorm:"type:varchar(200)"`
	TextModel     string         `json:"text_model" gorm:"type:varchar(128)"`
	Ratio         string         `json:"ratio" gorm:"type:varchar(12)"`
	Guide         string         `json:"guide,omitempty" gorm:"type:text"`
	SkillCategory string         `json:"skill_category" gorm:"type:varchar(50)"`
	SkillIDs      []int          `json:"skill_ids" gorm:"type:text;serializer:json"`
	WorkCategory  string         `json:"work_category" gorm:"type:varchar(50)"`
	Tools         []string       `json:"tools" gorm:"type:text;serializer:json"`
	SortOrder     int            `json:"sort_order" gorm:"index"`
	Status        int            `json:"status" gorm:"index;default:1"`
}

func (Industry) TableName() string { return "industry" }

func initialIndustries() []Industry {
	return []Industry{
		{Name: "全能创作", Icon: "sparkles", InputKind: "image", Tools: []string{"remake", "canvas", "edit"}, SortOrder: 10},
		{Name: "短剧漫剧", Icon: "clapperboard", InputKind: "script", Title: "今天，想讲个什么故事？", Placeholder: "粘贴故事梗概，或上传 TXT、Markdown 剧本，和导演一起拆分场景与镜头。", Guide: "优先梳理人物关系、剧情节奏和分场，保持角色造型与镜头连续。", SkillCategory: "短剧漫剧", WorkCategory: "短剧", Tools: []string{"canvas", "edit", "remake"}, SortOrder: 20},
		{Name: "电商带货", Icon: "shopping-bag", InputKind: "image", Title: "今天，想展示哪款商品？", Placeholder: "上传商品图，描述核心卖点、目标人群和使用场景。", Guide: "围绕商品实拍特征、用户痛点与使用场景设计展示镜头，避免虚构产品功效。", Ratio: "9:16", SkillCategory: "商业广告", WorkCategory: "商业广告", Tools: []string{"remake", "edit", "canvas"}, SortOrder: 30},
		{Name: "品牌广告", Icon: "aperture", InputKind: "image", Title: "想让观众记住什么？", Placeholder: "说说品牌、受众和想传达的信息，或上传视觉参考图。", Guide: "先明确品牌主张和目标受众，围绕核心信息设计视觉叙事和收尾。", SkillCategory: "商业广告", WorkCategory: "商业广告", Tools: []string{"canvas", "remake", "edit"}, SortOrder: 40},
		{Name: "音乐 MV", Icon: "music", InputKind: "audio", Title: "给这首歌配一幅画面", Placeholder: "上传音乐，描述歌曲情绪、节奏和你想看到的画面。", Guide: "根据用户提供的歌曲段落、歌词或节奏设计画面和转场。未取得音频内容时不要臆测节拍。", SkillCategory: "音乐MV", WorkCategory: "音乐 MV", Tools: []string{"edit", "canvas", "remake"}, SortOrder: 50},
		{Name: "游戏宣传", Icon: "gamepad-2", InputKind: "video", Title: "想展示哪段游戏高光？", Placeholder: "上传游戏片段，描述玩法亮点、角色和宣传片风格。", Guide: "围绕玩法亮点、角色动作和关键反馈安排镜头，区分实机素材与概念演绎。", SkillCategory: "动漫游戏", WorkCategory: "动画游戏", Tools: []string{"edit", "remake", "canvas"}, SortOrder: 60},
		{Name: "动画短片", Icon: "film", InputKind: "image", Title: "想让谁动起来？", Placeholder: "上传角色参考图，描述故事、动作和动画风格。", Guide: "先明确角色造型、动作和美术风格，保持场景与角色连续。", SkillCategory: "动漫游戏", WorkCategory: "动画游戏", Tools: []string{"canvas", "edit", "remake"}, SortOrder: 70},
	}
}

// 仅在空表初始化。管理员改名、停用或重新排序后不覆盖。
func seedIndustries() error {
	var count int64
	if err := DB.Model(&Industry{}).Count(&count).Error; err != nil || count > 0 {
		return err
	}
	items := initialIndustries()
	return DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&items).Error
}

func Industries(public bool) (items []Industry, err error) {
	q := DB.Order("sort_order asc, id asc")
	if public {
		q = q.Where("status = ?", ContentStatusOn).Omit("Guide", "SkillIDs")
	}
	err = q.Find(&items).Error
	if public || err != nil {
		return
	}
	var ids []int
	for _, row := range items {
		ids = append(ids, row.SkillIDs...)
	}
	if len(ids) == 0 {
		return
	}
	var list []Skill
	if err = DB.Select("id", "title").Where("id IN ?", ids).Find(&list).Error; err != nil {
		return
	}
	names := make(map[int]string, len(list))
	for _, skill := range list {
		names[skill.Id] = skill.Title
	}
	for i, row := range items {
		items[i].SkillNames = make(map[int]string)
		for _, id := range row.SkillIDs {
			if name := names[id]; name != "" {
				items[i].SkillNames[id] = name
			}
		}
	}
	return
}

func ActiveIndustry(id int) (Industry, error) {
	var row Industry
	err := DB.Where("status = ?", ContentStatusOn).First(&row, id).Error
	return row, err
}

func SaveIndustry(row *Industry) error {
	if row.Id == 0 {
		return DB.Create(row).Error
	}
	var current Industry
	if err := DB.First(&current, row.Id).Error; err != nil {
		return err
	}
	return DB.Model(&current).Select("*").Omit("id").Updates(row).Error
}

func (row Industry) RecommendedSkills() ([]*Skill, error) {
	// 先展示指定技能，再按栏目补齐。下架、删除、未公开的技能不会回传。
	public := func() *gorm.DB {
		return DB.Model(&Skill{}).Omit("Graph").Where("status = ? AND (user_id = 0 OR review_status = ?)", SkillStatusOn, SkillReviewPublished)
	}
	result := make([]*Skill, 0, 4)
	if len(row.SkillIDs) > 0 {
		var pinned []*Skill
		if err := public().Where("id IN ?", row.SkillIDs).Find(&pinned).Error; err != nil {
			return nil, err
		}
		for _, id := range row.SkillIDs {
			for _, item := range pinned {
				if item.Id == id {
					result = append(result, item)
					break
				}
			}
		}
	}
	if len(result) == 4 || (len(row.SkillIDs) > 0 && row.SkillCategory == "") {
		return result, nil
	}
	q := public()
	if row.SkillCategory != "" {
		q = q.Where("category = ?", row.SkillCategory)
	}
	if len(row.SkillIDs) > 0 {
		q = q.Where("id NOT IN ?", row.SkillIDs)
	}
	var extra []*Skill
	err := q.Order("sort_order desc, id desc").Limit(4 - len(result)).Find(&extra).Error
	return append(result, extra...), err
}

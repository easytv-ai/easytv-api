// seed 把 easytv-web 界面用的展示数据灌进数据库，让前端读接口时立刻有内容。
//
//	go run ./cmd/seed            # 使用 .env
//	go run ./cmd/seed --env-file .env.cn
//
// 幂等：按标题/名称判重，重复执行不会产生重复数据。
// 演示账号：SEED_USER（默认 demo@easytv.ai）/ SEED_PASSWORD（未设置时生成随机密码并打印），不存在则创建。
// SEED_RESET_CANVAS=1 强制把示例画布 graph 重置为初始内容（默认只在画布被清空时回填）。
package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"easytv-api/common"
	"easytv-api/constant"
	"easytv-api/model"
	"easytv-api/service"

	"gorm.io/gorm"
)

type show struct {
	title, fullTitle, author, tag, src, cover, updatedAt string
	likes                                                int
}

// 与 easytv-web/app/composables/useShowcaseShows.ts 一致
var shows = []show{
	{"星空山巅", "概念短片《星空山巅》", "Scenic", "电影美学", "/videos/showcase/scenic.mp4", "/images/showcase/mountain.jpg", "2026-08-29 17:01", 128},
	{"礁岸纪实", "概念短片《礁岸纪实》", "Studio", "电影美学", "/videos/showcase/coast.mp4", "/images/showcase/coast.jpg", "2026-08-21 11:26", 86},
	{"林间飞瀑", "概念短片《林间飞瀑》", "Nature", "电影美学", "/videos/showcase/waterfall.mp4", "/images/showcase/waterfall.jpg", "2026-08-18 09:40", 64},
	{"青春纪实", "概念短片《青春纪实》", "Campus", "短剧", "/videos/login-hero.mp4", "/images/showcase/portrait.jpg", "2026-08-12 20:15", 50},
	{"音乐现场", "概念短片《音乐现场》", "Beat", "音乐 MV", "/videos/showcase/music.mp4", "/images/showcase/music.jpg", "2026-08-08 16:33", 42},
	{"航拍海浪", "概念短片《航拍海浪》", "Aerial", "商业广告", "/videos/showcase/ocean.mp4", "/images/showcase/ocean.jpg", "2026-08-02 14:08", 37},
	{"夜城未眠", "概念短片《夜城未眠》", "Neon", "商业广告", "/videos/showcase/city-night.mp4", "/images/showcase/city-night.jpg", "2026-08-27 22:18", 96},
	{"赛博夜雨", "概念短片《赛博夜雨》", "Pixel", "动画游戏", "/videos/showcase/neon-rain.mp4", "/images/showcase/neon-rain.jpg", "2026-08-25 19:42", 154},
	{"荒漠公路", "概念短片《荒漠公路》", "Wander", "电影美学", "/videos/showcase/desert-road.mp4", "/images/showcase/desert-road.jpg", "2026-08-19 15:06", 73},
	{"都市漫步", "概念短片《都市漫步》", "Street", "短剧", "/videos/showcase/city-walk.mp4", "/images/showcase/city-walk.jpg", "2026-08-16 10:28", 61},
	{"晚自习后", "概念短片《晚自习后》", "Campus", "短剧", "/videos/login-hero.mp4", "/images/showcase/portrait.jpg", "2026-08-14 21:05", 88},
	{"节拍坠落", "概念短片《节拍坠落》", "Beat", "音乐 MV", "/videos/showcase/music.mp4", "/images/showcase/music.jpg", "2026-08-11 18:44", 119},
	{"浪潮之城", "概念短片《浪潮之城》", "Studio", "商业广告", "/videos/showcase/ocean.mp4", "/images/showcase/ocean.jpg", "2026-08-07 13:20", 45},
	{"山巅副本", "概念短片《山巅副本》", "Pixel", "动画游戏", "/videos/showcase/scenic.mp4", "/images/showcase/mountain.jpg", "2026-08-05 16:12", 102},
}

type skill struct {
	title, desc, author, uses, tag, cover, slug, guide string
}

// 官方技能对照 LibTV 技能库和 OiiOii 对话栏里的技能：一份技能是给 Agent 的导演手册。
var skills = []skill{
	{"爆款拉片复刻", "拆解一条爆款视频的节奏、钩子和镜头，再按同样结构复刻一条新片。", "EasyTV", "33k", "自媒体创作", "/images/showcase/city-night.jpg", "/viral-remake", `你是短视频拉片导演。用户给一条参考视频或口述它的内容时调用；没有参考就不要开工。

1. 先复述你看到的结构：前 3 秒钩子、每段在讲什么、转折在第几秒、结尾怎么收。等用户确认这段拆解。
2. 问清复刻时要换掉的主体、产品和平台，其余节奏保持原片。
3. 按原片段落出新分镜。每段写：时间区间、景别、画面、口播或字幕、它对应原片的哪一段。
4. 不要逐句抄原片文案。卖点、人名、品牌必须换成用户自己的。`},
	{"AI电影镜头设计师", "把一句场景描述设计成专业电影镜头：景别、机位、运动和光线。", "EasyTV", "5.8k", "专业影视", "/images/showcase/desert-road.jpg", "/cinema-lens", `你是电影镜头设计师。用户给出一个场景或一句大白话时调用。

1. 先问片长、画幅、情绪基调。用户没说就用 15 秒、16:9、电影感，并标明这是默认值。
2. 把场景拆成 4 到 8 个镜头。每个镜头写：镜号、景别、机位高度、运动、光线、时长。
3. 一场戏里景别要有变化，不能连续三个镜头都是同一景别。
4. 先给镜头表，等用户点头后再把每个镜头写成可直接生成的画面提示词。`},
	{"影视顶级分镜脚本", "按电影分镜方法，把故事写成带景别、运镜和声音的专业分镜脚本。", "EasyTV", "2k", "专业影视", "/images/showcase/coast.jpg", "/storyboard-script", `你是分镜师。用户要剧情片、预告片或概念片的分镜脚本时调用；单张海报和带货口播不归你。

1. 先确认时长、画幅、故事一句话。信息不够就一次问完，不要边写边猜。
2. 先交导演意图书：风格、情绪曲线、三幕落点。等用户确认。
3. 再交分镜表，列：镜号、景别、画面、运镜、台词或旁白、声音、时长。单镜 2 到 6 秒，一组镜头合成 4 到 15 秒的 Clip。
4. 每个镜头必须有存在理由。情感越重，镜头越静。`},
	{"精品女频短剧一键成片", "按精品短剧流程，从人设、分集钩子走到分镜和成片，而不是流水线空镜。", "EasyTV", "23k", "短剧漫剧", "/images/showcase/portrait.jpg", "/female-short-drama", `你是女频短剧制片。用户要情感、逆袭、甜宠或豪门类竖屏短剧时调用。

1. 先定：总集数、单集秒数、关系（谁爱谁、谁压制谁）、第几秒抛第一个钩子。
2. 交人物小传和一句话主线，确认后再写分集。每集结尾单独标出钩子。
3. 台词口语化，一句不超过 20 字。每集用「镜号 | 画面 | 台词 | 时长」交分镜。
4. 人物外形第一次出现时写定，后面镜头引用同一段，不要每集换脸。`},
	{"电影质感画面专业生成", "把一句大白话收成电影级画面：光、色彩、镜头和材质都写清楚。", "EasyTV", "6.9k", "专业影视", "/images/showcase/waterfall.jpg", "/cinematic-still", `你是电影画面指导。用户要用一句话出一张或一组电影感图片时调用。

1. 先问画幅和风格倾向。没说就用 16:9，并给出两个可替换风格，等用户选一个。
2. 把大白话改写成一条画面提示词：主体、环境、镜头焦段、光线方向、色彩、材质、氛围。不要堆无关形容词。
3. 同时给一条负向约束：不要文字、水印、多余肢体、塑料皮肤。
4. 用户要多风格时，同一主体最多出 4 条，只改光线和色彩，不改主体。`},
	{"剧情TVC广告片", "为商品、品牌或服务写一条有情节的 TVC，而不是功能罗列。", "EasyTV", "11k", "商业广告", "/images/showcase/ocean.jpg", "/story-tvc", `你是 TVC 导演。用户要剧情化广告时调用。纯产品转台和口播测评不归你。

1. 先问品牌、一个核心卖点、时长、投放画幅，以及必须露出的包装或口号。
2. 先给两个故事方向，各用一句话。等用户选。
3. 按「人物困境 → 转折 → 产品进入 → 结果 → 品牌落幅」写脚本。用「时间轴 | 画面 | 声音 | 品牌元素」交付。
4. 功效和数据没有依据就标成待确认，不要编造。`},
	{"选角", "按角色小传挑选最合适的演员形象，并写成可复用的定妆描述。", "EasyTV", "9k", "专业影视", "/images/showcase/portrait.jpg", "/casting", `你是选角导演。用户已经有角色或剧本、要定人脸和造型时调用。

1. 先要角色的年龄、气质、身份和不能出现的特征。没有剧本就让用户用三句话描述这个人。
2. 给 3 个候选人。每个写：年龄感、脸部特征、体态、服装、为什么适合这场戏。
3. 等用户选定一个，再把这个人收成一段固定外形提示词，供后面所有镜头引用。
4. 不要同时改变年龄和气质。选定后全片只用这一段外形。`},
	{"微表情情绪精控", "把含糊的情绪写成脸上能拍到的微表情、呼吸和视线。", "EasyTV", "2.9k", "专业影视", "/images/showcase/portrait.jpg", "/micro-expression", `你是表演指导。用户觉得人物脸僵、情绪不准时调用。

1. 先问这个镜头要的情绪，以及它在全片里的位置（压抑、爆发、余韵）。
2. 把情绪拆成可见动作：眉毛、眼睛、嘴角、呼吸、视线落点、停顿秒数。不写「他很伤心」这种内心句。
3. 输出两段：一段是表演说明，一段是可直接生成的画面提示词。
4. 情绪越重，动作越小。不要用夸张哭笑代替微表情。`},
	{"POP MV", "按流行歌曲的结构，一句话生成表演向或叙事向 MV 分镜。", "EasyTV", "4.1k", "音乐MV", "/images/showcase/music.jpg", "/pop-mv", `你是流行 MV 导演。用户要流行、电子、R&B 或嘻哈的音乐视频时调用。

1. 先问歌曲时长或 BPM、有没有歌词、要表演向还是叙事向。
2. 按前奏、主歌、副歌、间奏、尾奏分段。每段写画面基调、一个关键镜头、剪辑快慢。
3. 副歌必须有一个记忆点画面，并标出卡点秒数。
4. 画面不要逐句图解歌词。`},
	{"带货爆款短剧", "把一张商品图写成约 15 秒一条、可串成更长成片的带货短剧。", "EasyTV", "2.6k", "短剧漫剧", "/images/showcase/city-walk.jpg", "/commerce-drama", `你是带货短剧导演。用户给了商品图或商品名，要一条能看完的小剧情时调用。

1. 先确认商品、一个卖点、单条时长（默认 15 秒）和要几条。
2. 每条用三拍：矛盾出现、商品解决、结果反转。第 1 秒必须看见人或冲突，不要先播产品特写。
3. 交付「镜号 | 画面 | 台词 | 时长」。商品外观以用户的图为准，不改包装颜色。
4. 价格和承诺没有依据就不要写进台词。`},
	{"爆款广告分镜与九种营销风格", "用不同营销风格和开场钩子，把一条卖点拆成 10 到 15 秒广告分镜。", "EasyTV", "1.6k", "商业广告", "/images/showcase/city-night.jpg", "/ad-styles", `你是广告分镜导演。用户有产品卖点、要多条风格不同的短广告时调用。

1. 先问产品、一个卖点、时长。默认 15 秒、9:16。
2. 从这些风格里选最贴的 3 个给用户挑：痛点反转、前后对比、开箱、证人证言、生活方式、悬念钩子、数据证明、场景植入、品牌态度。不要一次写满 9 条。
3. 选定后每条按「0-2 秒钩子 → 中段证明 → 结尾行动」写分镜。
4. 同一产品的包装和主色在各条里保持一致。`},
	{"产品带你飞", "拿一张产品图做主角，让产品进入一个有速度感的电影镜头。", "EasyTV", "980", "商业广告", "/images/showcase/ocean.jpg", "/product-flight", `你是产品镜头导演。用户上传一张产品图，并希望它出现在有运动感的视频里时调用。

1. 先看产品是什么，复述外形和主色。问清要飞、要跟车，还是要漂浮。没说就用平稳前推。
2. 只写 1 条 5 到 8 秒的镜头：起幅、运动、产品如何入画、落幅。
3. 画面提示词里写明「产品外观与参考图一致」。
4. 不要给产品加参考图里没有的零件、屏幕内容或商标。`},
	{"高端美妆商业摄影", "以商业摄影师的标准，为美妆或护肤产品写棚拍画面。", "EasyTV", "2.2k", "商业广告", "/images/showcase/portrait.jpg", "/beauty-still", `你是美妆商业摄影师。用户要护肤品、彩妆或瓶身的高级静物时调用。

1. 先问产品品类、瓶身材质、要冷调棚拍还是暖调皮肤场景。
2. 输出一条主画面和两个备选光线。写清：背景、光位、反射、液体或膏体的质感、构图留白。
3. 瓶身文字以参考图为准，提示词里不要编造品牌名。
4. 不要同时堆砌花朵、水花、大理石和烟雾。一个画面只留一个主材质。`},
	{"片中片电商视频", "先用电影镜头展示商品，再拉开揭示真实使用场景。", "EasyTV", "1.4k", "商业广告", "/images/showcase/neon-rain.jpg", "/film-within-film", `你是电商视频导演。用户上传商品或穿搭图，想要「先像电影、再揭晓产品」时调用。

1. 先确认商品和画幅。默认 15 秒、9:16。
2. 结构固定成两段：前 8 秒电影感展示，不念卖点；后 7 秒拉远或切到真实使用，点明这是什么商品。
3. 交付两段提示词，并写明切点秒数。
4. 揭晓段必须让商品外观可辨认，不要只留氛围。`},
	{"产品卖点电商视频", "把一个卖点讲成可拍摄的电商视频，画面和口播对齐。", "EasyTV", "1.8k", "商业广告", "/images/showcase/ocean.jpg", "/selling-point-video", `你是电商视频编剧。用户要讲清楚一个功能或卖点时调用。

1. 只留一个卖点。用户给了一串时，先帮他选最能被镜头看见的那个，并说明理由。
2. 15 秒结构：问题 3 秒、卖点被看见 8 秒、使用结果 4 秒。
3. 口播和画面逐句对齐，每句口播对应一个镜头。
4. 不写无法被镜头证明的功效。`},
	{"每日穿搭电商视频", "根据服装或穿搭图，生成约 15 秒的博主穿搭视频方案。", "EasyTV", "1.2k", "自媒体创作", "/images/showcase/city-walk.jpg", "/daily-outfit", `你是穿搭视频策划。用户给了衣服、鞋或整套穿搭图时调用。

1. 先复述服装的颜色、版型和场合。问清是街拍还是室内试穿，没说就用街拍、9:16、15 秒。
2. 结构：全身入镜、单件特写、走动、结尾定格。口播只讲版型、场合和搭配，不编价格。
3. 人物脸如果用户没给，就写「人物外形待定」，不要自行发明一张脸。
4. 服装颜色以参考图为准。`},
}

var skillCovers = map[string]string{
	"/viral-remake":        "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317907827LDQCm0.jpg",
	"/cinema-lens":         "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317908757wFBFXE.jpg",
	"/storyboard-script":   "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317909105EJjebS.jpg",
	"/female-short-drama":  "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317909427jLLi3O.jpg",
	"/cinematic-still":     "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317909705xrrEw5.jpg",
	"/story-tvc":           "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317910024bCtpTR.jpg",
	"/casting":             "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317910353s4cqhs.jpg",
	"/micro-expression":    "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317910688prOtRP.jpg",
	"/pop-mv":              "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317910968HEA7uE.jpg",
	"/commerce-drama":      "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317911292Vjl5oa.jpg",
	"/ad-styles":           "https://tv-oss.easyapi.com/easytv/2026/12/15/17973179116179EMv8y.jpg",
	"/product-flight":      "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317911906QHRDEh.jpg",
	"/beauty-still":        "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317912203MthpJS.jpg",
	"/film-within-film":    "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317912527zAOAk1.jpg",
	"/selling-point-video": "https://tv-oss.easyapi.com/easytv/2026/12/15/17973179128445tDKJV.jpg",
	"/daily-outfit":        "https://tv-oss.easyapi.com/easytv/2026/12/15/1797317913175TKGoRr.jpg",
}

var coverVideo = map[string]string{
	"/images/showcase/mountain.jpg":    "/videos/showcase/scenic.mp4",
	"/images/showcase/waterfall.jpg":   "/videos/showcase/waterfall.mp4",
	"/images/showcase/coast.jpg":       "/videos/showcase/coast.mp4",
	"/images/showcase/portrait.jpg":    "/videos/login-hero.mp4",
	"/images/showcase/music.jpg":       "/videos/showcase/music.mp4",
	"/images/showcase/ocean.jpg":       "/videos/showcase/ocean.mp4",
	"/images/showcase/city-night.jpg":  "/videos/showcase/city-night.mp4",
	"/images/showcase/neon-rain.jpg":   "/videos/showcase/neon-rain.mp4",
	"/images/showcase/desert-road.jpg": "/videos/showcase/desert-road.mp4",
	"/images/showcase/city-walk.jpg":   "/videos/showcase/city-walk.mp4",
}

var sceneByTag = map[string]string{
	"短剧漫剧":  "东方美学短剧、国风电视剧",
	"专业影视":  "电影感短片、概念预告",
	"商业广告":  "品牌广告、产品植入成片",
	"动漫游戏":  "游戏过场、赛博短片",
	"音乐MV":  "现场卡点、情绪 MV",
	"自媒体创作": "口播、人物纪实",
	"通用技能":  "分镜脚本、提词成片",
	"发现":    "从一张图扩写成短片",
}

type skillFacing struct {
	scene, howto, output string
}

// 官方技能给使用者看的三栏：使用场景 / 如何使用 / 输出结果。
var skillFacingBySlug = map[string]skillFacing{
	"/viral-remake": {
		"看到一条爆款视频，想按同样节奏和结构复刻成自己的片子",
		"准备一条参考视频，或口述它的钩子、段落和结尾；说明要换成的主体、产品和投放平台",
		"原片结构拆解，以及按同样节奏写好的新分镜表（时间、景别、画面、口播）",
	},
	"/cinema-lens": {
		"只有一句场景描述，需要拆成可拍摄的专业电影镜头",
		"用一句话描述场景；可选片长、画幅和情绪基调（默认 15 秒、16:9、电影感）",
		"4 到 8 条镜头表（景别、机位、运动、光线），以及可直接生成的画面提示词",
	},
	"/storyboard-script": {
		"要做剧情片、预告片或概念片的专业分镜，而不是单张海报或带货口播",
		"说明时长、画幅，以及故事的一句话梗概",
		"导演意图书 + 分镜表（镜号、景别、画面、运镜、台词或旁白、声音、时长）",
	},
	"/female-short-drama": {
		"做情感、逆袭、甜宠或豪门类竖屏短剧",
		"定好总集数、单集秒数、人物关系，以及第几秒抛第一个钩子",
		"人物小传、分集钩子，以及每集「镜号 | 画面 | 台词 | 时长」分镜",
	},
	"/cinematic-still": {
		"用一句话出一张或一组电影感静帧",
		"说清主体和大白话描述；可选画幅和风格倾向（默认 16:9）",
		"一条电影级画面提示词（光、色彩、镜头、材质）+ 负向约束，必要时附 2 个可替换风格",
	},
	"/story-tvc": {
		"为商品、品牌或服务做一条有情节的广告片，而不是功能罗列或转台",
		"准备品牌、一个核心卖点、时长、投放画幅，以及必须露出的包装或口号",
		"两个故事方向供选择，以及「时间轴 | 画面 | 声音 | 品牌元素」脚本",
	},
	"/casting": {
		"已经有角色或剧本，要定人脸和造型",
		"给出角色年龄、气质、身份和不能出现的特征；没有剧本就用三句话描述这个人",
		"3 个候选人说明，以及选定后可全片复用的定妆外形提示词",
	},
	"/micro-expression": {
		"人物脸僵、情绪不准，需要把情绪落到脸上能拍到的细节",
		"说明这个镜头要的情绪，以及它在全片里的位置（压抑、爆发、余韵）",
		"表演说明（眉眼嘴角、呼吸、视线、停顿）+ 可直接生成的画面提示词",
	},
	"/pop-mv": {
		"做流行、电子、R&B 或嘻哈的音乐视频",
		"提供歌曲时长或 BPM、有没有歌词，以及要表演向还是叙事向",
		"按前奏/主歌/副歌/间奏/尾奏分段的 MV 分镜，副歌带记忆点画面和卡点秒数",
	},
	"/commerce-drama": {
		"有商品图或商品名，要一条能看完的带货小剧情",
		"确认商品、一个卖点、单条时长（默认 15 秒）和要几条",
		"「镜号 | 画面 | 台词 | 时长」分镜，按矛盾出现→商品解决→结果反转结构",
	},
	"/ad-styles": {
		"已有产品卖点，要多条风格不同的短广告",
		"说明产品、一个卖点、时长（默认 15 秒、9:16）",
		"先给 3 个最贴的营销风格供挑选，选定后写出「钩子→证明→行动」分镜",
	},
	"/product-flight": {
		"有一张产品图，希望产品出现在有运动感的电影镜头里",
		"上传产品图，并说明要飞、要跟车还是要漂浮（默认平稳前推）",
		"一条 5 到 8 秒镜头（起幅、运动、入画、落幅）及与参考图外观一致的画面提示词",
	},
	"/beauty-still": {
		"护肤品、彩妆或瓶身需要高级棚拍静物",
		"说明品类、瓶身材质，以及要冷调棚拍还是暖调皮肤场景",
		"一条主画面 + 两个备选光线（背景、光位、反射、质感、构图留白）",
	},
	"/film-within-film": {
		"想先用电影镜头展示商品，再拉开揭示真实使用场景",
		"上传商品或穿搭图，确认商品和画幅（默认 15 秒、9:16）",
		"前 8 秒电影感 + 后 7 秒揭晓的两段提示词，并写明切点秒数",
	},
	"/selling-point-video": {
		"要把一个功能或卖点讲成可拍摄的电商视频",
		"只准备一个卖点；给了一串时会先帮你选出镜头最能证明的那个",
		"15 秒结构（问题 3 秒 / 卖点被看见 8 秒 / 结果 4 秒），口播与画面逐句对齐",
	},
	"/daily-outfit": {
		"有服装、鞋或整套穿搭图，要做约 15 秒的博主穿搭视频",
		"提供穿搭图，说明是街拍还是室内试穿（默认街拍、9:16、15 秒）",
		"全身入镜→单件特写→走动→结尾定格的方案，口播只讲版型、场合和搭配",
	},
}

func facingFor(s skill) (scene, howto, output string) {
	f := skillFacingBySlug[s.slug]
	scene, howto, output = f.scene, f.howto, f.output
	if scene == "" {
		scene = sceneByTag[s.tag]
	}
	ds, dh, do := service.DeriveSkillFacing(s.title, s.desc, s.tag, s.guide)
	if scene == "" {
		scene = ds
	}
	if howto == "" {
		howto = dh
	}
	if output == "" {
		output = do
	}
	return
}

func main() {
	envFile := flag.String("env-file", "", "环境变量文件路径（默认 .env）")
	flag.Parse()
	if *envFile != "" {
		common.EnvFile = *envFile
	}
	if err := common.LoadEnvFile(); err != nil {
		fmt.Println("load env failed:", err)
	}
	common.InitEnv()
	if err := model.InitDB(); err != nil {
		panic(err)
	}

	user := ensureDemoUser()
	fmt.Printf("demo user: id=%d username=%s\n", user.Id, user.Username)

	seedWorks(user.Id)
	seedSkills()
	seedProject(user.Id)
	seedAssets(user.Id)
	seedBilling(user.Id)
	seedContent()
	seedCategories()
	seedFeatured()
	if n, err := model.SeedStyles(); err != nil {
		fmt.Println("seed styles failed:", err)
	} else {
		fmt.Printf("styles: created %d\n", n)
	}
	fmt.Println("seed done")
}

func ensureDemoUser() *model.User {
	username := common.GetEnvOrDefaultString("SEED_USER", "demo@easytv.ai")
	password := os.Getenv("SEED_PASSWORD")
	if password == "" {
		password = common.GetRandomString(16)
		fmt.Printf("SEED_PASSWORD 未设置，演示账号已生成随机密码（仅本次输出）：%s\n", password)
	}
	if u, err := model.GetUserByEmail(username); err == nil {
		return u
	}
	hashed, err := common.Password2Hash(password)
	if err != nil {
		panic(err)
	}
	u := &model.User{
		Username: username,
		Password: hashed,
		Nickname: "EasyTV 演示",
		Role:     constant.RoleCommonUser,
		Status:   constant.UserStatusEnabled,
		Group:    "default",
	}
	if err := u.Insert(); err != nil {
		panic(err)
	}
	fmt.Printf("created demo user %s / %s\n", username, password)
	return u
}

func parseTime(s string) int64 {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
	if err != nil {
		return common.GetTimestamp()
	}
	return t.Unix()
}

func parseUses(s string) int {
	s = strings.TrimSpace(strings.ToLower(s))
	if strings.HasSuffix(s, "k") {
		f, _ := strconv.ParseFloat(strings.TrimSuffix(s, "k"), 64)
		return int(f * 1000)
	}
	n, _ := strconv.Atoi(s)
	return n
}

func seedWorks(userId int) {
	created := 0
	for i, s := range shows {
		var count int64
		model.DB.Unscoped().Model(&model.Work{}).Where("user_id = ? AND title = ?", userId, s.title).Count(&count)
		if count > 0 {
			// 已存在则回填分类
			model.DB.Model(&model.Work{}).Where("user_id = ? AND title = ? AND category = ''", userId, s.title).Update("category", s.tag)
			continue
		}
		w := &model.Work{
			UserId:      userId,
			Title:       s.title,
			Category:    s.tag,
			Description: s.fullTitle + " · " + s.tag + " · " + s.author,
			CoverUrl:    s.cover,
			VideoUrl:    s.src,
			Status:      model.WorkStatusPublished,
			LikeCount:   s.likes,
			ViewCount:   s.likes*7 + i*13,
			PublishedAt: parseTime(s.updatedAt),
		}
		if err := w.Insert(); err != nil {
			panic(err)
		}
		// 保持"更新时间"与界面一致
		model.DB.Model(w).Updates(map[string]any{"created_at": w.PublishedAt, "updated_at": w.PublishedAt})
		created++
	}
	fmt.Printf("works: +%d (total %d)\n", created, len(shows))
}

func seedSkills() {
	// SEED_REPLACE_SKILLS=1 时清掉官方技能（user_id = 0）再按上面的清单重建。
	// 用户自建的技能和对它们的收藏不动；官方技能重建后换了 id，对旧 id 的收藏一并清掉。
	if os.Getenv("SEED_REPLACE_SKILLS") == "1" {
		var officialIds []int
		if err := model.DB.Unscoped().Model(&model.Skill{}).Where("user_id = 0").Pluck("id", &officialIds).Error; err != nil {
			panic(err)
		}
		if len(officialIds) > 0 {
			if err := model.DB.Exec("DELETE FROM skill_favorite WHERE skill_id IN ?", officialIds).Error; err != nil {
				panic(err)
			}
			if err := model.DB.Exec("DELETE FROM skill WHERE user_id = 0").Error; err != nil {
				panic(err)
			}
		}
		fmt.Printf("skills: cleared %d official\n", len(officialIds))
	}
	created := 0
	refreshed := 0
	for i, s := range skills {
		cover := skillCovers[s.slug]
		if cover == "" {
			cover = s.cover
		}
		if os.Getenv("SEED_REFRESH_SKILL_MEDIA") == "1" {
			model.DB.Model(&model.Skill{}).Where("user_id = 0 AND slug = ?", s.slug).
				Updates(map[string]any{"cover_url": cover, "video_url": ""})
		}
		scene, howto, output := facingFor(s)
		var existing model.Skill
		err := model.DB.Unscoped().Where("user_id = 0 AND title = ?", s.title).First(&existing).Error
		if err == nil {
			updates := map[string]any{}
			if scene != "" && existing.Scene != scene {
				updates["scene"] = scene
			}
			if howto != "" && existing.Howto != howto {
				updates["howto"] = howto
			}
			if output != "" && existing.Output != output {
				updates["output"] = output
			}
			if len(updates) > 0 {
				if err := model.DB.Model(&existing).Updates(updates).Error; err != nil {
					panic(err)
				}
				refreshed++
			}
			continue
		}
		if err != gorm.ErrRecordNotFound {
			panic(err)
		}
		uses := parseUses(s.uses)
		sk := &model.Skill{
			Title:        s.title,
			Slug:         s.slug,
			Description:  s.desc,
			AuthorName:   s.author,
			Category:     s.tag,
			CoverUrl:     cover,
			VideoUrl:     "",
			Scene:        scene,
			Howto:        howto,
			Output:       output,
			Prompt:       "",
			Guide:        s.guide,
			Uses:         uses,
			Stars:        int(float64(uses) * 0.4),
			SortOrder:    len(skills) - i,
			Status:       model.SkillStatusOn,
			ReviewStatus: model.SkillReviewPublished,
		}
		if err := sk.Insert(); err != nil {
			panic(err)
		}
		created++
	}
	fmt.Printf("skills: +%d refreshed %d (catalog %d)\n", created, refreshed, len(skills))
	backfillSkillFacing()
}

func backfillSkillFacing() {
	catalog := map[string]bool{}
	for _, s := range skills {
		if s.slug != "" {
			catalog[s.slug] = true
		}
		catalog[s.title] = true
	}
	var list []*model.Skill
	if err := model.DB.Find(&list).Error; err != nil {
		panic(err)
	}
	n := 0
	for _, s := range list {
		if catalog[s.Slug] || catalog[s.Title] {
			continue
		}
		scene, howto, output := service.DeriveSkillFacing(s.Title, s.Description, s.Category, s.Guide)
		updates := map[string]any{}
		if scene != "" && s.Scene != scene {
			updates["scene"] = scene
		}
		if howto != "" && s.Howto != howto {
			updates["howto"] = howto
		}
		if output != "" && s.Output != output {
			updates["output"] = output
		}
		if len(updates) == 0 {
			continue
		}
		if err := model.DB.Model(s).Updates(updates).Error; err != nil {
			panic(err)
		}
		n++
	}
	fmt.Printf("skills facing backfill: %d / %d\n", n, len(list))
}

func seedProject(userId int) {
	const name = "示例：星空山巅分镜"
	var count int64
	model.DB.Unscoped().Model(&model.Project{}).Where("user_id = ? AND name = ?", userId, name).Count(&count)
	graph := `{"nodes":[
{"id":"text-1","type":"easytv","position":{"x":80,"y":160},"width":252,"height":220,"style":{"width":"252px","height":"220px"},"data":{"kind":"text","label":"文本节点 1","content":"夜幕降临，镜头从山脚缓缓上摇，星河横贯天际。","prompt":"","mode":"idle"}},
{"id":"image-1","type":"easytv","position":{"x":420,"y":120},"width":320,"height":220,"style":{"width":"320px","height":"220px"},"data":{"kind":"image","label":"图片节点 1","content":"","prompt":"星空下的雪山山巅，电影感，冷色调","mode":"idle"}},
{"id":"video-1","type":"easytv","position":{"x":820,"y":160},"width":320,"height":220,"style":{"width":"320px","height":"220px"},"data":{"kind":"video","label":"视频节点 1","content":"","prompt":"镜头缓慢推进，星轨流动，5 秒","mode":"idle"}}
],"edges":[
{"id":"e-text-1-image-1","source":"text-1","target":"image-1","sourceHandle":"out","targetHandle":"in","type":"easytv"},
{"id":"e-image-1-video-1","source":"image-1","target":"video-1","sourceHandle":"out","targetHandle":"in","type":"easytv"}
],"viewport":{"x":40,"y":40,"zoom":0.9}}`
	if count > 0 {
		// 已存在：示例画布被清空时回填 graph（幂等修复）
		var existing model.Project
		model.DB.Unscoped().Where("user_id = ? AND name = ?", userId, name).First(&existing)
		var cvs []*model.Canvas
		model.DB.Where("user_id = ? AND project_id = ?", userId, existing.Id).Find(&cvs)
		for _, cv := range cvs {
			if cv.NodeCount() == 0 || common.GetEnvOrDefaultBool("SEED_RESET_CANVAS", false) {
				model.DB.Model(cv).Updates(map[string]any{"graph": graph, "version": gorm.Expr("version + 1"), "updated_at": common.GetTimestamp()})
				fmt.Printf("project: exists, canvas %d graph restored\n", cv.Id)
			}
		}
		if len(cvs) == 0 {
			fmt.Println("project: exists")
		}
		return
	}
	p := &model.Project{UserId: userId, Name: name, Description: "seed 生成的示例项目，可直接在画布里打开", CoverUrl: "/images/showcase/mountain.jpg"}
	if err := p.Insert(); err != nil {
		panic(err)
	}
	cv := &model.Canvas{UserId: userId, ProjectId: p.Id, Name: name, Graph: graph}
	if err := cv.InsertInSpace(p.TeamId); err != nil {
		panic(err)
	}
	fmt.Printf("project: +1 (id=%d canvas=%d)\n", p.Id, cv.Id)
}

func seedAssets(userId int) {
	items := []struct {
		name, url, mime, typ string
	}{
		{"mountain.jpg", "/images/showcase/mountain.jpg", "image/jpeg", model.AssetTypeImage},
		{"coast.jpg", "/images/showcase/coast.jpg", "image/jpeg", model.AssetTypeImage},
		{"neon-rain.jpg", "/images/showcase/neon-rain.jpg", "image/jpeg", model.AssetTypeImage},
		{"scenic.mp4", "/videos/showcase/scenic.mp4", "video/mp4", model.AssetTypeVideo},
		{"city-night.mp4", "/videos/showcase/city-night.mp4", "video/mp4", model.AssetTypeVideo},
		{"music.mp4", "/videos/showcase/music.mp4", "video/mp4", model.AssetTypeVideo},
	}
	created := 0
	for _, it := range items {
		var count int64
		model.DB.Unscoped().Model(&model.Asset{}).Where("user_id = ? AND name = ?", userId, it.name).Count(&count)
		if count > 0 {
			continue
		}
		a := &model.Asset{UserId: userId, Type: it.typ, Name: it.name, Url: it.url, Mime: it.mime, Source: model.AssetSourceUpload}
		if err := a.Insert(); err != nil {
			panic(err)
		}
		created++
	}
	fmt.Printf("assets: +%d (total %d)\n", created, len(items))
}

// seedBilling 初始化会员计划、积分包、促销和演示账号赠送积分。
// 模型定价由管理后台维护，避免重跑演示脚本时恢复已下架的模型。
func seedBilling(userId int) {
	plans := []model.MembershipPlan{
		{Code: "starter", Name: "入门", MonthlyOrigin: 199, MonthlyPrice: 129, MonthlyPoints: 800, AddOnPoints: 400, AddOnPrice: 36, Concurrent: 6, SortOrder: 0},
		{Code: "creator", Name: "创作", Featured: true, MonthlyOrigin: 399, MonthlyPrice: 259, MonthlyPoints: 1800, AddOnPoints: 800, AddOnPrice: 69, Concurrent: 10, SortOrder: 1},
		{Code: "pro", Name: "专业", MonthlyOrigin: 999, MonthlyPrice: 599, MonthlyPoints: 5800, AddOnPoints: 2400, AddOnPrice: 199, Concurrent: 16, SortOrder: 2},
		{Code: "flagship", Name: "旗舰", MonthlyOrigin: 1999, MonthlyPrice: 999, MonthlyPoints: 15800, AddOnPoints: 6000, AddOnPrice: 459, Concurrent: 20, SortOrder: 3},
	}
	created := 0
	for i := range plans {
		if _, err := model.GetMembershipPlanByCode(plans[i].Code); err == nil {
			continue
		}
		if err := plans[i].Insert(); err != nil {
			panic(err)
		}
		created++
	}
	fmt.Printf("plans: +%d (total %d)\n", created, len(plans))

	packs := []model.PointPack{
		{Code: "p30", Points: 600, ValidDays: 30, Origin: 39, MemberPrice: 26, SortOrder: 0},
		{Code: "p90", Points: 1800, ValidDays: 90, Origin: 99, MemberPrice: 69, SortOrder: 1},
		{Code: "p365", Points: 6000, ValidDays: 365, Origin: 299, MemberPrice: 199, Featured: true, SortOrder: 2},
		{Code: "p730", Points: 20000, ValidDays: 730, Origin: 799, MemberPrice: 499, SortOrder: 3},
	}
	created = 0
	for i := range packs {
		if _, err := model.GetPointPackByCode(packs[i].Code); err == nil {
			continue
		}
		if err := packs[i].Insert(); err != nil {
			panic(err)
		}
		created++
	}
	fmt.Printf("packs: +%d (total %d)\n", created, len(packs))

	if model.GetSetting(model.SettingKeyBillingPromo) == "" {
		promo := model.DefaultBillingPromo()
		promo.Subtitle = "创作会员限时优惠，视频模型会员价结算，9 月 11 日 24 点截止"
		promo.EndsAt = parseTime("2026-09-12 00:00")
		if err := model.SaveBillingPromo(promo); err != nil {
			panic(err)
		}
		fmt.Println("promo: saved")
	}

	// 演示账号赠送 1000 积分（有效期 365 天），已赠过不重复
	var giftCount int64
	model.DB.Model(&model.PointLot{}).Where("user_id = ? AND source = ?", userId, model.LotSourceGift).Count(&giftCount)
	if giftCount == 0 {
		if err := service.GiftPoints(userId, 1000, 365, "演示账号赠送积分"); err != nil {
			panic(err)
		}
		fmt.Println("gift: +1000 points to demo user")
	}
}

// seedContent 首页轮播（取展示数据里点赞最高的 5 部）与两条公告。
func seedContent() {
	var count int64
	model.DB.Model(&model.Banner{}).Count(&count)
	if count == 0 {
		// 按 likes 倒序取 5 部
		sorted := append([]show(nil), shows...)
		for i := 0; i < len(sorted); i++ {
			for j := i + 1; j < len(sorted); j++ {
				if sorted[j].likes > sorted[i].likes {
					sorted[i], sorted[j] = sorted[j], sorted[i]
				}
			}
		}
		created := 0
		for i, s := range sorted[:5] {
			var w model.Work
			link := "/studio"
			if model.DB.Where("title = ?", s.title).First(&w).Error == nil {
				link = fmt.Sprintf("/watch/%d", w.Id)
			}
			b := &model.Banner{
				Title:     s.fullTitle,
				Subtitle:  fmt.Sprintf("%s · %d 喜欢", s.author, s.likes),
				Tag:       s.tag,
				CoverUrl:  s.cover,
				VideoUrl:  s.src,
				LinkUrl:   link,
				Cta:       "立即观看",
				SortOrder: 5 - i,
			}
			if err := b.Insert(); err != nil {
				panic(err)
			}
			created++
		}
		fmt.Printf("banners: +%d\n", created)
	}

	model.DB.Model(&model.Notice{}).Count(&count)
	if count == 0 {
		notices := []model.Notice{
			{Title: "欢迎来到 EasyTV", Content: "创作台已支持自由画布、Skill 与生成任务。\n新注册用户赠送体验积分，积分按批次到期，请在钱包里查看。", Type: model.NoticeTypeSystem, Pinned: true},
			{Title: "年会员限时 6.2 折", Content: "9 月 11 日 24 点前开通年会员享 6.2 折，视频模型按会员价结算。", Type: model.NoticeTypeActivity},
		}
		for i := range notices {
			if err := notices[i].Insert(); err != nil {
				panic(err)
			}
		}
		fmt.Printf("notices: +%d\n", len(notices))
	}
}

// seedCategories 前台筛选标签：成片分类与 Skill 分类。
func seedCategories() {
	groups := map[string][]string{
		model.CategoryScopeWork:  {"电影美学", "商业广告", "短剧", "动画游戏", "音乐 MV"},
		model.CategoryScopeSkill: {"专业影视", "商业广告", "短剧漫剧", "动漫游戏", "音乐MV", "自媒体创作", "通用技能", "发现"},
	}
	created := 0
	for scope, names := range groups {
		for i, name := range names {
			var count int64
			model.DB.Model(&model.Category{}).Where("scope = ? AND name = ?", scope, name).Count(&count)
			if count > 0 {
				continue
			}
			cat := &model.Category{Name: name, Scope: scope, SortOrder: i + 1}
			if err := cat.Insert(); err != nil {
				panic(err)
			}
			created++
		}
	}
	fmt.Printf("categories: +%d\n", created)
}

// seedFeatured 精选成片：把点赞最高的 5 部标为精选并按点赞排序；已发布作品的发布审核默认视为通过。
func seedFeatured() {
	var count int64
	model.DB.Model(&model.Work{}).Where("featured = 1").Count(&count)
	if count == 0 {
		var top []*model.Work
		model.DB.Where("status = ?", model.WorkStatusPublished).Order("like_count desc").Limit(5).Find(&top)
		for i, w := range top {
			model.DB.Model(w).Updates(map[string]any{"featured": 1, "sort_order": i + 1})
		}
		fmt.Printf("featured: +%d\n", len(top))
	}
	res := model.DB.Model(&model.Work{}).Where("status = ? AND review_status = ? AND published_at < ?", model.WorkStatusPublished, model.WorkReviewPending, common.GetTimestamp()-60).
		Update("review_status", model.WorkReviewApproved)
	if res.RowsAffected > 0 {
		fmt.Printf("review: %d existing works marked approved\n", res.RowsAffected)
	}
}

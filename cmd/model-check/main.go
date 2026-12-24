// model-check 从标准输入读取 Web 生成的报价样本。仅调用纯计算函数，不连接数据库或发起任务。
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"easytv-api/model"
	"easytv-api/service"
	"easytv-api/service/providers"
)

type sample struct {
	Resolution, Size, Quality, Clarity     string
	Member, Audio                          bool
	Duration, Images, VideoSeconds, Points int
}
type row struct {
	Price   model.ModelPrice
	Params  json.RawMessage
	Samples []sample
}

func main() {
	var rows []row
	if err := json.NewDecoder(os.Stdin).Decode(&rows); err != nil || len(rows) == 0 {
		fmt.Fprintln(os.Stderr, "无有效报价样本", err)
		os.Exit(1)
	}
	failed, total := 0, 0
	for _, r := range rows {
		price := &r.Price
		if price.Factors != nil {
			raw, err := json.Marshal(price.Factors)
			if err != nil {
				panic(err)
			}
			price.PriceFactors = string(raw)
		}
		var opts service.VideoOptions
		if price.Type == "video" {
			facts := providers.FactsFromDetail(&providers.GatewayModelDetail{Model: price.Model, Params: r.Params})
			opts = service.ResolveVideoOptions(price, facts.Video)
		}
		before := failed
		for _, c := range r.Samples {
			total++
			base := price.EffectivePointsPerUnit
			if c.Member {
				base = price.EffectiveMemberPointsPerUnit
			}
			points := base
			valid := true
			switch price.Type {
			case "video":
				seconds := c.Duration
				if seconds == -1 {
					seconds = opts.SmartSeconds
				}
				valid = !opts.Conflict && (len(opts.Resolutions) == 0 || slices.Contains(opts.Resolutions, strings.ToUpper(c.Resolution))) &&
					(c.Duration == -1 || len(opts.Durations) == 0 || slices.Contains(opts.Durations, c.Duration))
				if price.Unit == "second" {
					base *= seconds
				}
				factor := price.ChargeFactorForTask(c.Resolution, seconds, c.VideoSeconds > 0, c.VideoSeconds, c.Images, c.Audio)
				points = model.ScalePoints(base, factor)
			case "image":
				size := c.Size
				if size == "" {
					size = service.ImageSizeResolver(price.Model, "16:9", c.Clarity)
				}
				tier := model.NormalizePriceImageTier(size, 0, 0)
				quality := model.ImageQualityForTask(c.Quality, c.Clarity)
				points = model.ScalePoints(base, price.ImageChargeFactorForTask(tier, quality, c.Images))
			default:
				if price.Unit == "second" {
					points *= c.Duration
				}
			}
			if !valid || c.Points != points {
				if before == failed {
					fmt.Fprintf(os.Stderr, "%s 样本 %+v，API=%d，参数可用=%t\n", price.Model, c, points, valid)
				}
				failed++
			}
		}
	}
	fmt.Printf("已对照 %d 个模型，共 %d 个报价样本，%d 个异常\n", len(rows), total, failed)
	if failed > 0 {
		os.Exit(1)
	}
}

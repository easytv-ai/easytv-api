package billingexpr

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"easytv-api/common"
)

// 中国法定节假日日历 —— 表达式函数 holiday() / workday() 的数据源。
//
// 语义约定：
//   - 条目是「放假日期」。判断按表达式传入时区的自然日进行，`holiday(tz)` = 该日放假，
//     `workday(tz)` = 该日既不是周六周日、也不放假。
//   - **调休上班的周末不算工作日**：本规则的口径是「周一至周五（不含中国法定节假日）」，
//     所以补班的周六周日仍按空闲时段计费，日历里不必也不应写它们。
//   - 日历可由后台覆盖（setting 键 `billing_setting.holidays`，见 setting/billing_setting），
//     覆盖后无需发版；未配置（DB 里没有该键）时用本文件内置的默认日历。
//   - 未覆盖年份按「无节假日」处理并打一条告警，避免静默把整年都算成空闲时段。

//go:embed cn_holidays.json
var cnHolidaysJSON []byte

const holidayDateLayout = "2006-01-02"

// maxHolidayRangeDays 单条区间条目的最大天数：防手滑写出一个横跨数月的区间。
const maxHolidayRangeDays = 31

type holidayDefaultsFile struct {
	Note   string            `json:"note"`
	Source map[string]string `json:"source"`
	Dates  []string          `json:"dates"`
}

var (
	defaultHolidaysOnce sync.Once
	defaultHolidays     []string
)

// DefaultHolidayDates 返回内置默认日历的条目（原始写法，可能含区间）。
func DefaultHolidayDates() []string {
	defaultHolidaysOnce.Do(func() {
		var f holidayDefaultsFile
		if err := json.Unmarshal(cnHolidaysJSON, &f); err != nil {
			common.SysError("[billingexpr] 内置节假日日历解析失败: " + err.Error())
			return
		}
		defaultHolidays = f.Dates
	})
	return slices.Clone(defaultHolidays)
}

var (
	holidaySourceMu sync.RWMutex
	holidaySource   func() []string
)

// SetHolidaySource 注册日历来源（由配置层注入，通常是它自己的 Holidays 字段）。
// 传 nil 恢复为内置默认日历。
func SetHolidaySource(fn func() []string) {
	holidaySourceMu.Lock()
	holidaySource = fn
	holidaySourceMu.Unlock()
}

// HolidayDates 返回当前生效的日历条目。
// 来源返回 nil（未配置）时回退内置默认日历；返回空切片表示"显式配置为空日历"。
func HolidayDates() []string {
	holidaySourceMu.RLock()
	src := holidaySource
	holidaySourceMu.RUnlock()

	if src == nil {
		return DefaultHolidayDates()
	}
	entries := src()
	if entries == nil {
		return DefaultHolidayDates()
	}
	return slices.Clone(entries)
}

// holidayCalendar 是解析后的日历：日期集合 + 已覆盖年份。
type holidayCalendar struct {
	days  map[string]struct{}
	years map[int]struct{}
}

func (c *holidayCalendar) isHoliday(t time.Time) bool {
	if !c.covers(t.Year()) {
		warnUncoveredYear(t.Year())
		return false
	}
	_, ok := c.days[t.Format(holidayDateLayout)]
	return ok
}

func (c *holidayCalendar) covers(year int) bool {
	_, ok := c.years[year]
	return ok
}

func (c *holidayCalendar) coveredYears() []int {
	years := make([]int, 0, len(c.years))
	for y := range c.years {
		years = append(years, y)
	}
	slices.Sort(years)
	return years
}

var (
	calendarMu  sync.Mutex
	calendarSrc []string
	calendarVal *holidayCalendar
)

// holidayCalendar 返回当前生效的解析结果，按条目内容缓存。
func holidayCalendarNow() *holidayCalendar {
	entries := HolidayDates()

	calendarMu.Lock()
	defer calendarMu.Unlock()
	if calendarVal != nil && slices.Equal(calendarSrc, entries) {
		return calendarVal
	}

	cal := buildHolidayCalendar(entries)
	calendarSrc = entries
	calendarVal = cal
	common.SysLog(fmt.Sprintf(
		"[billingexpr] 节假日日历已加载：覆盖年份 %v，共 %d 天（表达式函数 holiday()/workday() 生效）",
		cal.coveredYears(), len(cal.days),
	))
	return cal
}

func buildHolidayCalendar(entries []string) *holidayCalendar {
	cal := &holidayCalendar{
		days:  make(map[string]struct{}),
		years: make(map[int]struct{}),
	}

	var invalid []string
	for _, raw := range entries {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		start, end, ok := parseHolidayEntry(line)
		if !ok {
			invalid = append(invalid, line)
			continue
		}
		for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
			cal.days[d.Format(holidayDateLayout)] = struct{}{}
			cal.years[d.Year()] = struct{}{}
		}
	}
	if len(invalid) > 0 {
		common.SysError(fmt.Sprintf(
			"[billingexpr] 节假日日历有 %d 条无法解析，已忽略：%s（正确写法 YYYY-MM-DD 或 YYYY-MM-DD~YYYY-MM-DD）",
			len(invalid), strings.Join(invalid, ", "),
		))
	}
	return cal
}

// parseHolidayEntry 解析一条日历条目：单日 `2026-01-01` 或区间 `2026-02-15~2026-02-23`。
// 分隔符同时接受半角 ~ 与全角 ～。
func parseHolidayEntry(line string) (start, end time.Time, ok bool) {
	parts := strings.FieldsFunc(line, func(r rune) bool { return r == '~' || r == '～' })
	switch len(parts) {
	case 1:
		day, err := time.Parse(holidayDateLayout, strings.TrimSpace(parts[0]))
		if err != nil {
			return time.Time{}, time.Time{}, false
		}
		return day, day, true
	case 2:
		s, err1 := time.Parse(holidayDateLayout, strings.TrimSpace(parts[0]))
		e, err2 := time.Parse(holidayDateLayout, strings.TrimSpace(parts[1]))
		if err1 != nil || err2 != nil || e.Before(s) {
			return time.Time{}, time.Time{}, false
		}
		if int(e.Sub(s).Hours()/24)+1 > maxHolidayRangeDays {
			return time.Time{}, time.Time{}, false
		}
		return s, e, true
	default:
		return time.Time{}, time.Time{}, false
	}
}

var warnedUncoveredYears sync.Map

func warnUncoveredYear(year int) {
	if _, loaded := warnedUncoveredYears.LoadOrStore(year, struct{}{}); loaded {
		return
	}
	common.SysError(fmt.Sprintf(
		"[billingexpr] 节假日日历未覆盖 %d 年，workday()/holiday() 在该年按「无节假日」处理；请在后台『计费设置 → 节假日日历』补充，或更新内置日历后发版",
		year,
	))
}

// holidayFlagAt 指定时区的当天是否为法定节假日（1/0）。
func holidayFlagAt(tz string, at time.Time) int {
	if holidayCalendarNow().isHoliday(timeInZone(tz, at)) {
		return 1
	}
	return 0
}

// workdayFlagAt 指定时区的当天是否为工作日：周一至周五且不在节假日日历中（1/0）。
func workdayFlagAt(tz string, at time.Time) int {
	local := timeInZone(tz, at)
	if local.Weekday() == time.Saturday || local.Weekday() == time.Sunday {
		return 0
	}
	if holidayCalendarNow().isHoliday(local) {
		return 0
	}
	return 1
}

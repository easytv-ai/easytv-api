package service

import (
	"strings"
	"sync"
	"time"

	"easytv-api/model"
)

// agentLiveTextMax 写进任务、给对话栏滚动看的思考文字上限。
const agentLiveTextMax = 8000

// partialThought 从还没写完的模型正文里取出能给人看的部分。
// 正文是 JSON 时只取 thought 字符串（没闭合也先把已经写出的字交出来）；不是 JSON 就原样返回。
func partialThought(content string) string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "{") {
		return clipRunes(trimmed, agentLiveTextMax)
	}
	key := strings.Index(trimmed, `"thought"`)
	if key < 0 {
		return ""
	}
	rest := strings.TrimSpace(trimmed[key+len(`"thought"`):])
	if !strings.HasPrefix(rest, ":") {
		return ""
	}
	rest = strings.TrimSpace(rest[1:])
	if !strings.HasPrefix(rest, `"`) {
		return ""
	}
	var b strings.Builder
	esc := false
	for _, r := range rest[1:] {
		if esc {
			switch r {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteRune(r)
			}
			esc = false
			continue
		}
		if r == '\\' {
			esc = true
			continue
		}
		if r == '"' {
			break
		}
		b.WriteRune(r)
	}
	return clipRunes(b.String(), agentLiveTextMax)
}

// agentLive 把这一轮已经能看的思考写进还在跑的任务。完成时停掉，避免盖掉最终计划。
type agentLive struct {
	mu      sync.Mutex
	taskId  int
	reason  strings.Builder
	content strings.Builder
	extra   strings.Builder
	saved   string
	savedAt time.Time
	stopped bool
}

func newAgentLive(taskId int) *agentLive {
	return &agentLive{taskId: taskId}
}

func (a *agentLive) deltas(reason, content string) {
	if a == nil || (reason == "" && content == "") {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		return
	}
	a.reason.WriteString(reason)
	a.content.WriteString(content)
	a.flush(false)
}

func (a *agentLive) tool(line string) {
	if a == nil {
		return
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		return
	}
	if a.extra.Len() > 0 {
		a.extra.WriteString("\n\n")
	}
	a.extra.WriteString(line)
	a.flush(true)
}

func (a *agentLive) text() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.visible()
}

func (a *agentLive) sync() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		return
	}
	a.flush(true)
}

func (a *agentLive) stop() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.stopped = true
	a.mu.Unlock()
}

func (a *agentLive) visible() string {
	var b strings.Builder
	if reason := strings.TrimSpace(a.reason.String()); reason != "" {
		b.WriteString(reason)
	}
	if thought := strings.TrimSpace(partialThought(a.content.String())); thought != "" {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(thought)
	}
	if extra := strings.TrimSpace(a.extra.String()); extra != "" {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(extra)
	}
	return clipRunes(b.String(), agentLiveTextMax)
}

// flush 必须在持有 a.mu 时调用。
func (a *agentLive) flush(force bool) {
	if a.stopped || a.taskId <= 0 {
		return
	}
	text := a.visible()
	if text == "" || text == a.saved {
		return
	}
	if !force && !a.savedAt.IsZero() && time.Since(a.savedAt) < 200*time.Millisecond {
		return
	}
	if err := setRunningTaskText(a.taskId, text); err != nil {
		return
	}
	a.saved = text
	a.savedAt = time.Now()
}

// setRunningTaskText 只在任务还在跑时更新文本。已经写完计划的任务不会被后到的刷新盖掉。
func setRunningTaskText(id int, text string) error {
	if id <= 0 || text == "" {
		return nil
	}
	return model.DB.Model(&model.GenerationTask{}).
		Where("id = ? AND status = ?", id, model.TaskStatusRunning).
		Update("result_text", text).Error
}

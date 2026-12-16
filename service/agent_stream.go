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

// agentLive 把已经能看的思考写进还在跑的任务。完成时停掉，避免盖掉最终计划。
// reason / content 只装当前这一轮；一轮结束（endRound）后折进 history，和工具说明按发生顺序排在一起。
// 不分轮的话各轮正文是 {...}{...} 连在一起的 JSON，取 thought 永远只取到第一轮。
type agentLive struct {
	mu      sync.Mutex
	taskId  int
	reason  strings.Builder
	content strings.Builder
	history strings.Builder
	saved   string
	savedAt time.Time
	writing bool
	save    func(int, string) error
	stopped bool
}

func newAgentLive(taskId int) *agentLive {
	return &agentLive{taskId: taskId, save: setRunningTaskText}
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
	a.foldRound()
	a.appendHistory(line)
	a.flush(true)
}

// endRound 一轮模型返回后调用：把这一轮的思考折进 history，下一轮从空的开始。
func (a *agentLive) endRound() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		return
	}
	a.foldRound()
	a.flush(true)
}

// foldRound / appendHistory 必须在持有 a.mu 时调用。
func (a *agentLive) foldRound() {
	a.appendHistory(a.current())
	a.reason.Reset()
	a.content.Reset()
}

func (a *agentLive) appendHistory(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if a.history.Len() > 0 {
		a.history.WriteString("\n\n")
	}
	a.history.WriteString(text)
}

// current 当前这一轮已经能看的文字。
func (a *agentLive) current() string {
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
	return b.String()
}

func (a *agentLive) text() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.visible()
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
	text := strings.TrimSpace(a.history.String())
	if cur := a.current(); cur != "" {
		if text != "" {
			text += "\n\n"
		}
		text += cur
	}
	// 写得很长时留最新的：对话栏滚动看的是正在发生的这一轮
	return clipRunesTail(text, agentLiveTextMax)
}

// clipRunesTail 超长时保留末尾 max 个字符。
func clipRunesTail(text string, max int) string {
	r := []rune(text)
	if max <= 0 || len(r) <= max {
		return text
	}
	return string(r[len(r)-max:])
}

// flush 必须在持有 a.mu 时调用。接收模型输出不能等待数据库，每个任务至多一个在途更新。
// 进度只保留最新快照，最终文本由 CompleteTask 一次写入。
func (a *agentLive) flush(force bool) {
	if a.stopped || a.taskId <= 0 || a.writing {
		return
	}
	if !force && time.Since(a.savedAt) < 500*time.Millisecond {
		return
	}
	a.savedAt = time.Now()
	text := a.visible()
	if text == "" || text == a.saved {
		return
	}
	a.writing = true
	go func() {
		err := a.save(a.taskId, text)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.writing = false
		if err == nil {
			a.saved = text
		}
	}()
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

package service

import (
	"encoding/json"
	"strings"
	"testing"

	"easytv-api/model"
)

func audioDuration(t *testing.T, params, prompt string) int {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(WithAudioDuration(params, prompt)), &m); err != nil {
		t.Fatal(err)
	}
	return int(m["duration"].(float64))
}

// 客户端传的 duration 不采信：计费秒数只看实际要合成的文本。
func TestWithAudioDurationIgnoresClientDuration(t *testing.T) {
	long := ""
	for i := 0; i < 400; i++ {
		long += "字"
	}
	if got := audioDuration(t, `{"duration":1}`, long); got != 100 {
		t.Fatalf("duration:1 + 400 字 → %d 秒，应为 100", got)
	}
	if got := audioDuration(t, `{"duration":null}`, long); got != 100 {
		t.Fatalf("duration:null → %d 秒，应为 100", got)
	}
	if got := audioDuration(t, `{"duration":4611686018427387904}`, "你好世界"); got != 1 {
		t.Fatalf("超大 duration → %d 秒，应为 1", got)
	}
}

// 与网关执行同口径：单段且不带音色时合成的是整段 prompt，不能按那一段的短文本计费。
func TestWithAudioDurationFollowsWhatGetsSynthesized(t *testing.T) {
	long := ""
	for i := 0; i < 40; i++ {
		long += "字"
	}
	if got := audioDuration(t, `{"segments":[{"text":"a"}]}`, long); got != 10 {
		t.Fatalf("单段无音色 → %d 秒，应按 prompt 算 10", got)
	}
	if got := audioDuration(t, `{"segments":[{"text":"abcdefgh","voice":"v1"}]}`, long); got != 2 {
		t.Fatalf("单段带音色 → %d 秒，应按分段算 2", got)
	}
	// 两段各 8 字 = 4 秒，加一次 0.35 秒停顿，向上取整 5
	if got := audioDuration(t, `{"segments":[{"text":"abcdefgh"},{"text":"abcdefgh"},{"text":"  "}]}`, ""); got != 5 {
		t.Fatalf("两段 → %d 秒，应为 5", got)
	}
	if got := audioDuration(t, `{}`, ""); got != 1 {
		t.Fatalf("空文本 → %d 秒，应为 1", got)
	}
}

func TestResolutionFromSize(t *testing.T) {
	cases := map[string]string{"1920x1080": "1080P", "720x1280": "720P", " 1280X720 ": "720P", "": "", "auto": "", "0x720": "", "1x2x3": ""}
	for in, want := range cases {
		if got := resolutionFromSize(in); got != want {
			t.Errorf("resolutionFromSize(%q) = %q, want %q", in, got, want)
		}
	}
}

// 浏览器抽好的音轨：有服务端量到的时长就用它，申报值不参与；量不到时按体积兜底，不会低于申报值。
func TestPreparedBillableSeconds(t *testing.T) {
	got, err := preparedBillableSeconds(&model.Asset{Duration: 600, Size: 3_600_000}, 0.1)
	if err != nil || got != 600 {
		t.Fatalf("已知时长 600、申报 0.1 → %v %v，应为 600", got, err)
	}
	// 量不到（没有文件可探）：7.2 MB ≈ 1200 秒
	got, err = preparedBillableSeconds(&model.Asset{Size: 7_200_000}, 0.1)
	if err != nil || got != 1200 {
		t.Fatalf("按体积兜底 → %v %v，应为 1200", got, err)
	}
	got, err = preparedBillableSeconds(&model.Asset{Size: 60_000}, 45)
	if err != nil || got != 45 {
		t.Fatalf("申报值大于体积折算 → %v %v，应为 45", got, err)
	}
	if _, err = preparedBillableSeconds(&model.Asset{Duration: 3600}, 10); err == nil {
		t.Fatal("超过 20 分钟应拒绝")
	}
}

func TestTranscriptSeconds(t *testing.T) {
	r := TranscribeResult{Duration: 12, Segments: []TranscribeSegment{{Start: 0, End: 5}, {Start: 5, End: 30.5}}}
	if got := transcriptSeconds(r); got != 30.5 {
		t.Fatalf("got %v", got)
	}
}

// 加工文件清理只认画布作者自己的、或作者所在团队空间里的。
func TestMediaScopeOwns(t *testing.T) {
	solo := mediaScope{userId: 8}
	if !solo.owns(&model.Asset{UserId: 8}) {
		t.Fatal("自己的应可处置")
	}
	if solo.owns(&model.Asset{UserId: 9}) || solo.owns(&model.Asset{UserId: 9, TeamId: 3}) {
		t.Fatal("别人的不可处置")
	}
	team := mediaScope{userId: 8, teamId: 3}
	if !team.owns(&model.Asset{UserId: 9, TeamId: 3}) {
		t.Fatal("同团队空间里协作者的应可处置")
	}
	if team.owns(&model.Asset{UserId: 9, TeamId: 4}) || team.owns(&model.Asset{UserId: 9}) {
		t.Fatal("别的团队、别人个人空间的不可处置")
	}
	if (mediaScope{}).owns(&model.Asset{}) {
		t.Fatal("没有作者时什么都不处置")
	}
}

func TestAudioTaskPrice(t *testing.T) {
	p := &model.ModelPrice{Type: model.TaskTypeAudio, Model: "example-tts", Unit: model.PriceUnitMillionChars, PointsPerUnit: 3500, MemberPointsPerUnit: 2000}
	check := func(raw string, member bool, want int) {
		t.Helper()
		got, _, err := estimateAtPrice(p, raw, "", member)
		if err != nil || got != want {
			t.Fatalf("%s: got %d want %d, error %v", raw, got, want, err)
		}
	}
	for length, want := range map[int]int{32: 1, 240: 1, 285: 1, 286: 2, 1000: 4, 10000: 35} {
		check(WithAudioDuration(`{"audio_characters":1,"duration":1}`, strings.Repeat("🎙", length)), false, want)
	}
	check(WithAudioDuration(`{"segments":[{"text":"a"}]}`, strings.Repeat("字", 1000)), true, 2)
	check(WithAudioDuration(`{"segments":[{"text":"a","voice":"v"}]}`, strings.Repeat("字", 1000)), false, 1)
	check(WithAudioDuration(`{"segments":[{"text":"a","pause":3},{"text":"b"}]}`, strings.Repeat("字", 1000)), false, 1)
	p.Unit = model.PriceUnitMillionSeconds
	p.PointsPerUnit = 25000
	check(`{"transcribe":true,"duration":8}`, false, 1)
	check(`{"transcribe":true,"duration":40}`, false, 1)
	check(`{"transcribe":true,"duration":41}`, false, 2)
	if _, _, err := estimateAtPrice(p, `{"duration":0}`, "", false); err == nil {
		t.Fatal("缺少时长不能按零计费")
	}
}

func TestTranscribeModelSelection(t *testing.T) {
	prices := []*model.ModelPrice{}
	for _, name := range []string{"qwen-audio-3.0-tts-plus", "qwen-audio-3.0-realtime-plus", "whisper-1", "provider/qwen-asr-plus", "gpt-4o-mini-transcribe", "custom"} {
		p := &model.ModelPrice{Type: model.TaskTypeAudio, Model: name, Unit: model.PriceUnitSecond}
		if !strings.Contains(name, "asr") && !strings.Contains(name, "whisper") && !strings.Contains(name, "transcribe") {
			p.Abilities = model.AbilityTranscribe
		}
		prices = append(prices, p)
	}
	prices = append(prices, &model.ModelPrice{Model: "text-transcribe", Type: model.TaskTypeText, Unit: model.PriceUnitCall})
	names := pickPricedModelsByAbility(prices, model.AbilityTranscribe)
	if strings.Join(names, ",") != "custom,gpt-4o-mini-transcribe,provider/qwen-asr-plus,whisper-1" {
		t.Fatal(names)
	}
	if !prices[0].CanSynthesize() || prices[1].CanSynthesize() || prices[2].CanSynthesize() {
		t.Fatal("合成与实时、转写模型未隔离")
	}
}

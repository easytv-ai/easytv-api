package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"easytv-api/model"
)

type imsTransport func(*http.Request) (*http.Response, error)

func (f imsTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func imsTestClient(t *testing.T, transport imsTransport) *IMSClient {
	t.Helper()
	c, err := newIMSClient(func(key, fallback string) string {
		switch key {
		case "OSS_BUCKET":
			return "demo-bucket"
		case "IMS_ACCESS_KEY_ID", "IMS_ACCESS_KEY_SECRET", "IMS_SECURITY_TOKEN":
			return "test-" + key
		}
		return fallback
	})
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = transport
	return c
}

func TestIMSProbePlayback(t *testing.T) {
	client := imsTestClient(t, func(r *http.Request) (*http.Response, error) {
		var input struct{ Type, Media string }
		if r.Header.Get("x-acs-action") != "SubmitSyncMediaInfoJob" || r.Header.Get("Authorization") == "" || json.Unmarshal([]byte(r.URL.Query().Get("Input")), &input) != nil || input.Type != "OSS" || input.Media != "oss://demo-bucket/easytv/day/clip.webm" {
			t.Fatal("expected signed IMS media probe for bucket object")
		}
		return imsReply(200, `{"MediaInfoJob":{"Status":"Success","MediaInfoProperty":{"FileBasicInfo":{"Duration":"5.5"},"VideoStreamInfoList":[{"Width":"1920","Height":"1080","Rotate":"-90"}]}}}`)
	})
	j := &model.PlaybackJob{InputKey: "day/clip.webm"}
	if err := client.probePlayback(context.Background(), j); err != nil || j.Width != 1080 || j.Height != 1920 || j.Duration != 5.5 {
		t.Fatalf("cloud metadata: %+v, %v", j, err)
	}
	j.InputKey = "../escape"
	if !errors.Is(client.probePlayback(context.Background(), j), errPlaybackSource) {
		t.Fatal("accepted unsafe input")
	}
}

func imsReply(code int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// 阿里云 OpenAPI V3 文档中的公开示例，验证签名与云端协议一致。
func TestIMSSignACS3(t *testing.T) {
	c := IMSClient{keyID: "YourAccessKeyId", secret: "YourAccessKeySecret"}
	req, err := http.NewRequest(http.MethodPost, "https://ecs.cn-shanghai.aliyuncs.com/?ImageId=win2019_1809_x64_dtc_zh-cn_40G_alibase_20230811.vhd&RegionId=cn-shanghai", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("x-acs-action", "RunInstances")
	req.Header.Set("x-acs-version", "2014-05-26")
	req.Header.Set("x-acs-date", "2023-10-26T10:22:32Z")
	req.Header.Set("x-acs-signature-nonce", "3156853299f313e23d1673dc12e1703d")
	c.sign(req)
	if !strings.HasSuffix(req.Header.Get("Authorization"), "Signature=06563a9e1b43f5dfe96b81484da74bceab24a1d853912eee15083a6f0f3283c0") {
		t.Fatal("签名与阿里云公开示例不一致")
	}
}

func TestIMSSubmit(t *testing.T) {
	outputs, err := playbackOutputs(&model.PlaybackJob{PlaybackKey: strings.Repeat("a", 64), Attempt: 1, Width: 2160, Height: 3840})
	rates := []int{436, 904, 2404, 4904, 19904}
	if err != nil || len(outputs) != len(rates) {
		t.Fatalf("4K 档位不全 %v %v", outputs, err)
	}
	const base = "oss://demo-bucket/easytv/"
	c := imsTestClient(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.URL.Scheme != "https" || r.URL.Host != "ice.cn-hangzhou.aliyuncs.com" || r.URL.Path != "/" ||
			r.Header.Get("x-acs-action") != "SubmitTranscodeJob" || r.Header.Get("x-acs-version") != "2020-11-09" ||
			r.Header.Get("x-acs-security-token") != "test-IMS_SECURITY_TOKEN" || !strings.Contains(r.Header.Get("Authorization"), ";x-acs-security-token;") {
			t.Fatal("错误的 RPC 请求或 STS 签名")
		}
		q := r.URL.Query()
		if q.Get("ClientToken") != "stable-token" || !strings.Contains(q.Get("InputGroup"), base+"videos/原片 1.mp4") || !strings.Contains(r.URL.RawQuery, "%20") {
			t.Fatal("幂等参数或 OSS 输入路径错误")
		}
		var group []struct {
			Output        struct{ Type, Media string }
			ProcessConfig struct {
				Transcode struct {
					TemplateId      string
					OverwriteParams struct {
						Video, Audio, TransConfig, Container map[string]string
						MuxConfig                            struct{ Segment map[string]string }
					}
				}
			}
		}
		if err := json.Unmarshal([]byte(q.Get("OutputGroup")), &group); err != nil || len(group) != len(outputs) {
			t.Fatalf("输出数量错误 %v", err)
		}
		for i, item := range group {
			out := outputs[i]
			transcode := item.ProcessConfig.Transcode
			p := transcode.OverwriteParams
			if item.Output.Type != "OSS" || item.Output.Media != base+out.Key ||
				p.Video["LongShortMode"] != "true" || p.Video["Width"] != strconv.Itoa(out.Height) || p.Video["Height"] != strconv.Itoa(out.Width) ||
				p.Video["Bitrate"] != strconv.Itoa(rates[i]) || p.Video["Codec"] != "H.264" ||
				p.Audio["Codec"] != "AAC" || p.TransConfig["IsCheckReso"] != "true" || p.TransConfig["IsCheckVideoBitrate"] != "true" {
				t.Errorf("输出 %d 路径、画质或编码错误", i)
			}
			if i == 0 {
				if transcode.TemplateId != "S00000001-100021" || p.Container["Format"] != "mp4" || p.Audio["Bitrate"] != "64" || p.MuxConfig.Segment != nil {
					t.Error("预览转码配置错误")
				}
			} else if transcode.TemplateId != []string{"", "S00000001-200021", "S00000001-200031", "S00000001-200041", "S00000001-200041"}[i] ||
				p.Container["Format"] != "m3u8" || p.MuxConfig.Segment["Duration"] != "6" || p.Audio["Bitrate"] != "96" {
				t.Error("HLS 转码配置错误")
			}
		}
		return imsReply(200, "{\"TranscodeParentJob\":{\"ParentJobId\":\"parent-1\"}}")
	})
	id, err := c.Submit(context.Background(), "videos/原片 1.mp4", "stable-token", outputs)
	if err != nil || id != "parent-1" {
		t.Fatalf("任务提交失败 %s %v", id, err)
	}
}

func TestIMSRejectUnsafeSubmit(t *testing.T) {
	c := imsTestClient(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("非法输入不得发起付费任务")
		return nil, nil
	})
	valid := IMSOutput{"preview.mp4", 640, 360, 500}
	for _, outputs := range [][]IMSOutput{
		nil, {valid, valid}, {{"src.mp4", 640, 360, 500}}, {{"../victim.mp4", 640, 360, 500}},
		{{"{JobId}.mp4", 640, 360, 500}}, {{"preview.mp4", 641, 360, 500}}, {{"preview.m3u8", 640, 0, 500}},
		{{"invalid.mov", 640, 360, 500}},
	} {
		if _, err := c.Submit(context.Background(), "src.mp4", "stable", outputs); !IsIMSTerminal(err) {
			t.Errorf("应拒绝 %v", outputs)
		}
	}
}

func TestIMSPoll(t *testing.T) {
	const preview = "{\"JobId\":\"a\",\"Status\":\"Success\",\"Output\":{\"Media\":\"oss://demo-bucket/easytv/preview.mp4\"}}"
	const hls = "{\"JobId\":\"b\",\"Status\":\"Success\",\"Output\":{\"Media\":\"https://demo-bucket.oss-cn-hangzhou.aliyuncs.com/easytv/720/index.m3u8\"}}"
	outs := []IMSOutput{{Key: "preview.mp4"}, {Key: "720/index.m3u8"}}
	for _, tt := range []struct {
		name, status, children string
		done, failed           bool
	}{
		{"pending", "Processing", "", false, false},
		{"all outputs", "Success", hls + "," + preview, true, false},
		{"missing output", "Success", preview, false, true},
		{"duplicate output", "Success", preview + "," + preview, false, true},
		{"one failed", "Success", preview + ",{\"Status\":\"Fail\"}", false, true},
		{"all failed", "Fail", "", false, true},
		{"deleted", "Deleted", "", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := imsTestClient(t, func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("x-acs-action") != "GetTranscodeJob" || r.URL.Query().Get("ParentJobId") != "parent-1" {
					t.Fatal("查询参数错误")
				}
				return imsReply(200, "{\"TranscodeParentJob\":{\"ParentJobId\":\"parent-1\",\"Status\":\""+tt.status+"\",\"TranscodeJobList\":["+tt.children+"]}}")
			})
			done, err := c.Poll(context.Background(), "parent-1", outs)
			if done != tt.done || (err != nil) != tt.failed || IsIMSTerminal(err) != tt.failed {
				t.Fatalf("done=%v err=%v", done, err)
			}
		})
	}
}

func TestIMSErrorHandling(t *testing.T) {
	for _, tt := range []struct {
		status   int
		code     string
		terminal bool
	}{
		{0, "", false}, {403, "Forbidden", true}, {400, "Throttling.User", false}, {429, "", false}, {503, "", false},
	} {
		c := imsTestClient(t, func(*http.Request) (*http.Response, error) {
			if tt.status == 0 {
				return nil, errors.New("test-private-data")
			}
			return imsReply(tt.status, "{\"Code\":\""+tt.code+"\",\"Message\":\"test-private-data\"}")
		})
		_, err := c.Submit(context.Background(), "test-private-data.mp4", "stable", []IMSOutput{{"preview.mp4", 640, 360, 500}})
		if err == nil || IsIMSTerminal(err) != tt.terminal || strings.Contains(err.Error(), "test-private-data") {
			t.Errorf("%d 错误分类或脱敏失败 %v", tt.status, err)
		}
	}
}

package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"easytv-api/model"
)

type directTransport func(*http.Request) (*http.Response, error)

func (fn directTransport) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestDirectUploadInternalEndpoint(t *testing.T) {
	store, _ := multipartFixture()
	t.Setenv("OSS_INTERNAL_ENDPOINT", "oss-cn-hangzhou-internal.aliyuncs.com")
	internal, err := store.withVideoInternalEndpoint()
	if err != nil || internal.objectURL("v") != "https://examplebucket.oss-cn-hangzhou-internal.aliyuncs.com/demo/v" ||
		internal.BaseUrl != store.BaseUrl || internal.Endpoint != store.Endpoint || store.apiBase != "" {
		t.Fatal("only the server-side request host may change")
	}
	t.Setenv("OSS_INTERNAL_ENDPOINT", "oss-cn-beijing-internal.aliyuncs.com")
	if _, err := store.withVideoInternalEndpoint(); err == nil {
		t.Fatal("different region accepted")
	}
}

func TestDirectUploadChecksum(t *testing.T) {
	const etag = "0123456789abcdef0123456789abcdef-33"
	video := "0000ftypisom" + strings.Repeat("frame", 300)
	for _, tc := range []struct {
		name, mime, source string
		recovered, tracked bool
	}{
		{"ordinary", "video/mp4", model.AssetSourceUpload, false, true},
		{"recovered compose", "video/mp4", model.AssetSourceCompose, true, true},
		{"untracked", "video/mp4", model.AssetSourceUpload, false, false},
		{"audio", "audio/wav", model.AssetSourceUpload, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ticket := &directTicket{Key: "day/object", UploadId: "parts", PartCount: 1, Size: int64(len(video)),
				Mime: tc.mime, Source: tc.source, Exp: time.Now().Add(time.Minute).Unix()}
			store, _ := multipartFixture()
			reads := 0
			store.client = &http.Client{Transport: directTransport(func(r *http.Request) (*http.Response, error) {
				res := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}
				switch {
				case r.Method == "GET" && r.URL.Query().Get("uploadId") != "":
					if tc.recovered {
						res.StatusCode = http.StatusNotFound
					} else {
						body := fmt.Sprintf("<ListPartsResult><Part><PartNumber>1</PartNumber><ETag>part</ETag><Size>%d</Size></Part></ListPartsResult>", ticket.Size)
						res.Body = io.NopCloser(strings.NewReader(body))
					}
				case r.Method == "POST" && !tc.recovered:
				case r.Method == "HEAD":
					res.Header.Set("ETag", `"`+etag+`"`)
					res.ContentLength = ticket.Size
				case r.Method == "GET":
					if r.Header.Get("If-Match") != `"`+etag+`"` || r.Header.Get("Range") != "" {
						t.Fatal("expected a single conditional full object read")
					}
					reads++
					res.Header.Set("ETag", `"`+etag+`"`)
					res.ContentLength = ticket.Size
					res.Body = io.NopCloser(strings.NewReader(video))
				default:
					t.Fatalf("unexpected request %s", r.Method)
				}
				return res, nil
			})}
			trackedVideo := tc.tracked && ticketAsset(ticket).Type == model.AssetTypeVideo
			url, checksum, err := assembleDirectObject(store, ticket, trackedVideo)
			if err != nil || url != store.BaseUrl+"/demo/day/object" {
				t.Fatalf("assembly: %q %v", url, err)
			}
			if trackedVideo {
				if checksum != etag || reads != 0 {
					t.Fatal("merge must not read entire object")
				}
				digest, err := videoChecksum(context.Background(), store, ticket.Key, ticket.Size, etag)
				if err != nil || digest != uploadDigest(video) || reads != 1 {
					t.Fatalf("incorrect SHA-256 or read count %d", reads)
				}
			} else if checksum != etag || reads != 0 {
				t.Fatal("untracked or non-video upload changed")
			}
		})
	}
}

func TestDirectVideoChecksumRejectsChangedObject(t *testing.T) {
	const video = "0000ftypisom"
	ticket := &directTicket{Key: "day/clip.mp4", Mime: "video/mp4", Size: int64(len(video)), Exp: time.Now().Add(time.Minute).Unix()}
	for _, tc := range []struct {
		name, tag, body string
		status          int
	}{
		{"changed", "other", video, 200},
		{"incomplete", "tag", video[:11], 200},
		{"overrun", "tag", video + "x", 200},
		{"precondition", "tag", video, 412},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := multipartFixture()
			store.client = &http.Client{Transport: directTransport(func(r *http.Request) (*http.Response, error) {
				res := &http.Response{StatusCode: tc.status, ContentLength: ticket.Size, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body))}
				res.Header.Set("ETag", tc.tag)
				return res, nil
			})}
			if got, err := videoChecksum(context.Background(), store, ticket.Key, ticket.Size, "tag"); err == nil || got != "" {
				t.Fatal("invalid source must never produce a checksum")
			}
		})
	}
}

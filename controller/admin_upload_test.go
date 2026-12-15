package controller

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"easytv-api/service"

	"github.com/gin-gonic/gin"
)

func adminUploadRequest(t *testing.T, filename string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/admin/upload", &buf)
	c.Request.Header.Set("Content-Type", w.FormDataContentType())
	AdminUpload(c)
	return rec
}

type adminUploadResp struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Data    struct {
		Url  string `json:"url"`
		Mime string `json:"mime"`
		Size int64  `json:"size"`
	} `json:"data"`
}

// 真实文件走完整流程：落到本地存储目录，返回的地址能对上磁盘上的那份内容。
func TestAdminUploadSavesFileToStorage(t *testing.T) {
	dir := t.TempDir()
	old := service.DefaultStorage
	service.DefaultStorage = &service.LocalStorage{Dir: dir}
	t.Cleanup(func() { service.DefaultStorage = old })

	content := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte("banner"), 200)...)
	rec := adminUploadRequest(t, "首页 Banner.JPG", content)
	var resp adminUploadResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是 JSON：%s", rec.Body.String())
	}
	if !resp.Success {
		t.Fatalf("上传应当成功，得到：%s", resp.Message)
	}
	if resp.Data.Mime != "image/jpeg" || resp.Data.Size != int64(len(content)) {
		t.Fatalf("类型或大小不对：%+v", resp.Data)
	}
	if !strings.HasPrefix(resp.Data.Url, "/upload/") {
		t.Fatalf("本地存储应返回 /upload/ 开头的地址，得到 %q", resp.Data.Url)
	}
	saved, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(resp.Data.Url, "/upload/"))))
	if err != nil {
		t.Fatalf("返回的地址在存储目录里找不到文件：%v", err)
	}
	if !bytes.Equal(saved, content) {
		t.Fatal("落盘内容和上传的不一致")
	}
}

// 只收图片和视频：别的类型不落盘；空文件也拒掉。
func TestAdminUploadRejectsOtherTypes(t *testing.T) {
	store := &recordingStorage{}
	old := service.DefaultStorage
	service.DefaultStorage = store
	t.Cleanup(func() { service.DefaultStorage = old })

	for _, name := range []string{"page.html", "run.sh", "noext", "evil.svg.exe", "icon.svg"} {
		rec := adminUploadRequest(t, name, []byte("<script>alert(1)</script>"))
		var resp adminUploadResp
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.Success {
			t.Fatalf("%s 不该被接受", name)
		}
	}
	rec := adminUploadRequest(t, "empty.png", nil)
	var resp adminUploadResp
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Success {
		t.Fatal("空文件不该被接受")
	}
	if store.saved != 0 {
		t.Fatalf("被拒的文件不该写进存储，写了 %d 次", store.saved)
	}
}

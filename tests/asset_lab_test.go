package tests

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"easytv-api/service/providers"

	"github.com/joho/godotenv"
)

// Opt in only for the dedicated local lab account and database. All forms
// operate on fresh fixtures. Project purging additionally requires a dedicated opt-in.
func TestAssetLabHTTP(t *testing.T) {
	dir := os.Getenv("EASYTV_ASSET_LAB")
	if dir == "" {
		t.Skip("requires isolated local asset lab")
	}
	cfg, err := godotenv.Read(filepath.Join(dir, "lab.env"))
	upgrade := strings.Contains(cfg["SQL_DSN"], "@tcp(127.0.0.1:19386)/easytv_asset_lab?") && cfg["ROOT_USERNAME"] == "audit@demo.test"
	fresh := cfg["ROOT_USERNAME"] == "labadmin" && (strings.Contains(cfg["SQL_DSN"], "@tcp(127.0.0.1:33378)/easytv_asset_lab?") ||
		strings.Contains(cfg["SQL_DSN"], "@tcp(127.0.0.1:33379)/easytv_asset_lab?"))
	if err != nil || (!upgrade && !fresh) {
		t.Fatal("invalid lab configuration")
	}
	if cfg["UPLOAD_BASE_URL"] != "" {
		t.Fatal("leave UPLOAD_BASE_URL empty for local /upload/ routes")
	}
	port := os.Getenv("EASYTV_ASSET_LAB_PORT")
	if port != "18383" && port != "8383" && port != "18384" {
		t.Fatal("expected lab port")
	}
	host := "http://127.0.0.1:" + port
	client := &http.Client{Transport: &http.Transport{}, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	probe, err := client.Get(host + "/__asset-lab")
	if err != nil {
		t.Fatal("isolated service unavailable")
	}
	probe.Body.Close()
	if probe.StatusCode != http.StatusNoContent || probe.Header.Get("X-EasyTV-Lab") != "isolated" {
		t.Fatal("refusing to test a non-lab service")
	}
	type obj = map[string]any
	call := func(who obj, method, path string, body any, expected bool, uploadKey ...string) obj {
		t.Helper()
		var r io.Reader
		ct := "application/json"
		if b, ok := body.([]byte); ok {
			var buf bytes.Buffer
			w := multipart.NewWriter(&buf)
			kind, name := "image/png", "cover.png"
			if len(b) > 500 {
				kind, name = "video/mp4", "clip.mp4"
			}
			p, err := w.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="file"; filename="` + name + `"`}, "Content-Type": {kind}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = p.Write(b); err != nil {
				t.Fatal(err)
			}
			if len(uploadKey) > 1 {
				if err = w.WriteField("source", uploadKey[1]); err != nil {
					t.Fatal(err)
				}
			}
			if err = w.Close(); err != nil {
				t.Fatal(err)
			}
			r = &buf
			ct = w.FormDataContentType()
		} else if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, host+path, r)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", ct)
		if len(uploadKey) > 0 {
			req.Header.Set("Idempotency-Key", uploadKey[0])
		}
		if who != nil {
			req.Header.Set("EasyTV-User", fmt.Sprint(who["id"]))
			req.Header.Set("Authorization", "Bearer "+fmt.Sprint(who["access_token"]))
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var result struct {
			Success bool
			Message string
			Data    json.RawMessage
		}
		if err = json.NewDecoder(resp.Body).Decode(&result); err != nil {
			t.Fatalf("%s %s HTTP %d: %v", method, path, resp.StatusCode, err)
		}
		if result.Success != expected {
			t.Fatalf("%s %s expected success=%v, got %v %s", method, path, expected, result.Success, result.Message)
		}
		var out obj
		if len(result.Data) > 0 && string(result.Data) != "null" {
			if err := json.Unmarshal(result.Data, &out); err != nil {
				t.Fatalf("%s data: %s", path, err)
			}
		}
		return out
	}
	admin := call(nil, "POST", "/user/login", obj{"username": cfg["ROOT_USERNAME"], "password": cfg["ROOT_PASSWORD"]}, true)
	var u obj
	if upgrade {
		u = call(nil, "POST", "/user/login", obj{"username": "editor@demo.test", "password": cfg["LAB_FIXTURE_PASSWORD"]}, true)
	} else {
		u = call(nil, "POST", "/user/sms_login", obj{"mobile": "13900001567", "code": "547182"}, true)
	}
	suffix := strconv.FormatInt(time.Now().UnixMilli(), 10)
	raw, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	key := "lab-" + suffix
	cover := call(u, "POST", "/user/asset/upload", raw, true, key)
	replayed := call(u, "POST", "/user/asset/upload", raw, true, key)
	if cover["id"] != replayed["id"] {
		t.Fatal("duplicate upload consumed storage twice")
	}
	conflict := bytes.Clone(raw)
	conflict[len(conflict)-1] ^= 1
	call(u, "POST", "/user/asset/upload", conflict, false, key)
	t.Log("passed idempotent upload and conflicting retry")
	remove := func(scope string, ids ...any) {
		t.Helper()
		result := call(u, "POST", "/user/asset/remove", obj{"scope": scope, "ids": ids}, true)
		removed := result["removed"].([]any)
		if len(removed) != len(ids) || len(result["missing"].([]any)) != 0 {
			t.Fatalf("unexpected %s removal: %v", scope, result)
		}
		for i, id := range ids {
			if removed[i] != id {
				t.Fatalf("unexpected %s id: got %v, want %v", scope, removed[i], id)
			}
		}
	}
	lookup := func(query string, asset obj, expected bool) {
		t.Helper()
		res := call(u, "GET", "/user/asset?page=1&page_size=100"+query, nil, true)
		rows, _ := res["items"].([]any)
		for _, row := range rows {
			if row.(obj)["id"] == asset["id"] {
				if !expected {
					t.Fatalf("hidden file appeared in %s", query)
				}
				return
			}
		}
		if expected {
			t.Fatalf("file missing in %s", query)
		}
	}
	{
		mediaKey := "crop-" + suffix
		crop := call(u, "POST", "/user/asset/upload", raw, true, mediaKey, "media")
		aux := call(u, "POST", "/user/asset/upload", raw, true, "preview-"+suffix, "auxiliary")
		call(u, "POST", "/user/asset/upload", raw, false, mediaKey, "auxiliary")
		if crop["source"] != "media" || aux["purpose"] != "auxiliary" {
			t.Fatal("upload purpose missing")
		}
		lookup("", crop, false)
		lookup("", aux, false)
		attachment := call(u, "POST", "/user/asset/upload", raw, true, "skill-cover-"+suffix, "cover")
		lookup("&source=upload", attachment, false)
		lookup("", attachment, false)
		lookup("", cover, false)
		lookup("&source=upload", cover, true)
		lookup("&source=library", cover, false)
		path := "/user/asset/" + fmt.Sprint(crop["id"]) + "/library"
		save := obj{"category": "scene", "previous_category": ""}
		call(u, "PUT", "/user/asset/"+fmt.Sprint(aux["id"])+"/library", save, false)
		call(u, "PUT", path, obj{}, false)
		call(u, "PUT", path, save, true)
		call(u, "PUT", path, save, true)
		lookup("", crop, true)
		collected := call(u, "GET", "/user/asset/storage-summary", nil, true)
		lookup("&source=library&category=scene", crop, true)
		lookup("&source=library&category=prop", crop, false)
		lookup("&source=upload", crop, false)
		call(u, "PUT", path, obj{"category": "", "previous_category": "prop"}, false)
		call(u, "PUT", path, obj{"category": "", "previous_category": "scene"}, true)
		lookup("", crop, false)
		summary := call(u, "GET", "/user/asset/storage-summary", nil, true)
		if collected["billable_bytes"].(float64)-summary["billable_bytes"].(float64) != float64(len(raw)) {
			t.Fatal("saving and removing a processed file must change the quota exactly once")
		}
		if summary["project_bytes"].(float64) < float64(len(raw)) || summary["auxiliary_bytes"].(float64) < float64(len(raw)) {
			t.Fatal("processing or auxiliary bytes are missing")
		}
		t.Log("passed library opt-in, filters, auxiliary isolation, retry and revision checks")
	}
	title := "本地验证 " + suffix
	video, err := os.ReadFile(os.Getenv("EASYTV_ASSET_LAB_CLIP"))
	if err != nil {
		t.Fatal(err)
	}
	asset := call(u, "POST", "/user/asset/upload", video, true)
	// Reject stale local storage settings before creating a submission in the plaza.
	checkBytes := func(url any, want []byte) []byte {
		t.Helper()
		path := fmt.Sprint(url)
		if !strings.HasPrefix(path, "/upload/") {
			t.Fatal("not a local lab file")
		}
		resp, err := client.Get(host + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(want))+1))
		if resp.StatusCode != http.StatusOK || err != nil || !bytes.Equal(got, want) {
			t.Fatalf("media readback failed, HTTP %d", resp.StatusCode)
		}
		return got
	}
	checkBytes(cover["url"], raw)
	checkBytes(asset["url"], video)
	{
		// Only remove records created here. Both views point to the same asset ID.
		source := call(u, "POST", "/user/asset/upload", raw, true, "reference-"+suffix)
		id := source["id"]
		assetPath := "/user/asset/" + fmt.Sprint(id)
		save := obj{"category": "scene", "previous_category": ""}
		call(u, "PUT", assetPath+"/library", save, true)
		node := obj{"kind": "image", "assetId": id, "content": source["url"]}
		graph := obj{"nodes": []obj{{"id": "ref", "data": node}}, "edges": []any{}}
		canvas := call(u, "POST", "/user/canvas", obj{"name": "引用验证 " + suffix, "graph": graph}, true)
		canvasPath := "/user/canvas/" + fmt.Sprint(canvas["id"])
		reopen := func() obj {
			t.Helper()
			view := call(u, "GET", canvasPath, nil, true)
			data := view["graph"].(obj)["nodes"].([]any)[0].(obj)["data"].(obj)
			if data["assetId"] != id || data["content"] != source["url"] {
				t.Fatal("canvas lost its reference after removal")
			}
			return data
		}
		remove("library", id)
		lookup("", source, false)
		lookup("&source=upload", source, true)
		reopen()
		call(u, "PUT", assetPath+"/library", save, true)
		res := call(admin, "POST", "/user/asset/remove", obj{"scope": "upload", "ids": []any{id}}, true)
		if len(res["removed"].([]any)) != 0 || len(res["missing"].([]any)) != 1 {
			t.Fatal("foreign source removal did not respect ownership", res)
		}
		remove("upload", id)
		lookup("&source=upload", source, false)
		lookup("", source, true)
		remove("library", id)
		lookup("", source, false)
		lookup("&source=upload", source, false)
		reopen()
		node["prompt"] = "重新使用原图"
		call(u, "PUT", canvasPath, obj{"graph": graph, "version": canvas["version"], "snapshot": true}, true)
		call(u, "DELETE", canvasPath, nil, true)
		call(u, "GET", canvasPath, nil, false)
		call(u, "POST", canvasPath+"/restore", nil, true)
		data := reopen()
		if data["prompt"] != node["prompt"] {
			t.Fatal("canvas edit missing after restore")
		}
		// Lab servers disable model registration. Resolve the persisted input using
		// the authenticated asset endpoint, then send its bytes only to a local fake.
		input := call(u, "GET", "/user/asset/"+fmt.Sprint(data["assetId"]), nil, true)
		if input["url"] != data["content"] {
			t.Fatal("restored canvas resolves to a different file")
		}
		checkLabImageEdit(t, checkBytes(input["url"], raw), data["prompt"].(string))
		lookup("&source=upload", source, false)
		t.Log("passed independent source/library removal, canvas save, restore and reference readback")
	}
	if os.Getenv("EASYTV_LAB_PURGE") == "fresh-fixtures-only" {
		p := call(u, "POST", "/user/project", obj{"name": "purge-" + suffix}, true)
		projectPath := "/user/project/" + fmt.Sprint(p["id"])
		call(u, "POST", "/user/canvas", obj{"project_id": p["id"], "name": "purge-test", "graph": obj{"nodes": []any{}, "edges": []any{}}}, true)
		call(u, "DELETE", projectPath, nil, true)
		preview := call(u, "GET", projectPath+"/purge-preview", nil, true)
		call(u, "DELETE", projectPath+"/purge", nil, false)
		call(u, "DELETE", projectPath+"/purge?revision="+fmt.Sprint(preview["revision"]), nil, true)
		call(u, "POST", projectPath+"/restore", nil, false)
		t.Log("passed project purge")
	}
	skill := call(u, "POST", "/user/skill", obj{"title": title, "guide": "生成分镜示例", "cover_url": cover["url"], "video_asset_id": asset["id"]}, true)
	id := fmt.Sprint(skill["id"])
	skillPath := "/user/skill/" + id
	call(u, "POST", skillPath+"/submit", nil, true)
	reviewTokenFor := func(skillID any) string {
		items := call(admin, "GET", "/admin/skill?review_status=1&keyword="+suffix, nil, true)["items"].([]any)
		for _, val := range items {
			if row := val.(obj); row["id"] == skillID {
				if tok, ok := row["review_token"].(string); ok && tok != "" {
					return tok
				}
			}
		}
		t.Fatal("pending version missing")
		return ""
	}
	reviewToken := func() string { return reviewTokenFor(skill["id"]) }
	token := reviewToken()
	pending := call(u, "GET", skillPath, nil, true)
	withdrawBatch := skillPath + "/withdraw?target=pending&pending_version_id=" + fmt.Sprint(pending["pending_version_id"])
	call(u, "POST", skillPath+"/withdraw", nil, false)
	call(u, "POST", withdrawBatch, nil, true)
	call(u, "POST", skillPath+"/submit", nil, true)
	call(u, "POST", withdrawBatch, nil, false)
	call(admin, "PUT", "/admin/skill/"+id+"/review", obj{"action": "approve", "review_token": token}, false)
	token = reviewToken()
	call(u, "PUT", skillPath, obj{"title": "尝试直接覆盖"}, false)
	call(u, "PUT", skillPath, obj{"title": "独立草稿 " + suffix, "save_as_draft": true}, true)
	call(u, "PUT", "/user/asset/"+fmt.Sprint(cover["id"])+"/library", obj{"category": "scene", "previous_category": ""}, true)
	remove("library", cover["id"])
	call(admin, "PUT", "/admin/skill/"+id+"/review", obj{"action": "approve", "review_token": token}, true)
	current := call(nil, "GET", "/skill/"+id, nil, true)
	if current["title"] != title || current["cover_url"] != cover["url"] {
		t.Fatal("approval did not preserve original submission")
	}
	checkBytes(current["cover_url"], raw)
	if call(u, "GET", skillPath, nil, true)["title"] != "独立草稿 "+suffix {
		t.Fatal("draft lost on approval")
	}
	remove("upload", cover["id"], asset["id"])
	lookup("&source=upload", cover, false)
	lookup("&source=upload", asset, false)
	published := call(nil, "GET", "/skill/"+id, nil, true)
	checkBytes(published["cover_url"], raw)
	checkBytes(published["video_url"], video)
	marketplace := func() obj {
		t.Helper()
		list := call(nil, "GET", "/skill?source=community&keyword="+suffix, nil, true)
		items, _ := list["items"].([]any)
		for _, item := range items {
			if row, ok := item.(obj); ok && row["id"] == skill["id"] {
				return row
			}
		}
		return nil
	}
	card := marketplace()
	if card == nil || card["title"] != title {
		t.Fatal("community marketplace missing published skill or showing private draft")
	}
	checkBytes(card["cover_url"], raw)
	checkBytes(card["video_url"], video)
	// 已发布绑定可继续供同一技能送审，不要求先恢复库内原素材。
	call(u, "POST", skillPath+"/submit", nil, true)
	previousLive := published["published_version_id"]
	unpublish := func(version any) string {
		return skillPath + "/withdraw?target=published&published_version_id=" + fmt.Sprint(version) + "&pending_version_id=0"
	}
	call(u, "POST", unpublish(previousLive), nil, false)
	call(admin, "PUT", "/admin/skill/"+id+"/review", obj{"action": "approve", "review_token": reviewToken()}, true)
	updated := call(nil, "GET", "/skill/"+id, nil, true)
	if updated["published_version_id"] == previousLive || updated["title"] != "独立草稿 "+suffix {
		t.Fatal("resubmission did not publish the pinned draft")
	}
	checkBytes(updated["cover_url"], raw)
	checkBytes(updated["video_url"], video)
	call(admin, "PUT", "/admin/skill/"+id+"/review", obj{"action": "unpublish"}, false)
	call(admin, "PUT", "/admin/skill/"+id+"/review", obj{"action": "unpublish", "published_version_id": previousLive, "pending_version_id": 0}, false)
	call(u, "POST", unpublish(previousLive), nil, false)
	t.Log("passed post-approval removal of cover and example video, both files identical")
	call(u, "POST", skillPath+"/withdraw?target=published", nil, false)
	call(u, "POST", unpublish(updated["published_version_id"]), nil, true)
	call(nil, "GET", "/skill/"+id, nil, false)
	if marketplace() != nil {
		t.Fatal("community marketplace still lists the withdrawn skill")
	}
	t.Log("passed public marketplace card and media before and after unpublishing")
	if os.Getenv("EASYTV_LAB_PURGE") == "fresh-fixtures-only" {
		// Use a separate upload. Its library record can disappear, but a live
		// publication must keep the file and its original URL available.
		img := call(u, "POST", "/user/asset/upload", raw, true, "published-"+suffix)
		shared := call(u, "POST", "/user/skill", obj{"title": "发布保护 " + suffix, "guide": "生成分镜示例", "cover_url": img["url"], "video_asset_id": asset["id"]}, true)
		sharedID := fmt.Sprint(shared["id"])
		call(u, "POST", "/user/skill/"+sharedID+"/submit", nil, true)
		call(admin, "PUT", "/admin/skill/"+sharedID+"/review", obj{"action": "approve", "review_token": reviewTokenFor(shared["id"])}, true)
		remove("upload", img["id"])
		lookup("&source=upload", img, false)
		live := call(nil, "GET", "/skill/"+sharedID, nil, true)
		if live["cover_url"] != img["url"] {
			t.Fatal("published cover URL changed")
		}
		checkBytes(live["cover_url"], raw)
		call(u, "POST", "/user/skill/"+sharedID+"/withdraw?target=published&published_version_id="+fmt.Sprint(live["published_version_id"])+"&pending_version_id=0", nil, true)
		t.Log("passed published cover byte comparison after upload record removal")
	}
	t.Log("passed legacy URL, stale approval, pending media removal, byte comparison, independent draft and unpublish")
	project := call(u, "POST", "/user/project", obj{"name": "本地测试 " + suffix}, true)
	cv := call(u, "POST", "/user/canvas", obj{"name": "验证画布", "project_id": project["id"], "graph": obj{"nodes": []obj{{"id": "n1", "data": obj{"kind": "image", "prompt": "旧内容", "assetId": cover["id"], "content": cover["url"]}}}, "edges": []any{}}}, true)
	work := call(u, "POST", "/user/work", obj{"title": title, "asset_id": asset["id"], "cover_asset_id": cover["id"], "project_id": project["id"], "canvas_id": cv["id"], "show_process": true, "open_source": 1}, true)
	path := "/work/" + fmt.Sprint(work["id"])
	before := call(nil, "GET", path+"/process", nil, true)
	lookup("&source=upload", cover, false)
	lookup("&source=upload", asset, false)
	call(u, "PUT", "/user/canvas/"+fmt.Sprint(cv["id"]), obj{"graph": obj{"nodes": []any{}, "edges": []any{}}, "version": cv["version"]}, true)
	after := call(nil, "GET", path+"/process", nil, true)
	a, _ := json.Marshal(before)
	b, _ := json.Marshal(after)
	if !bytes.Equal(a, b) || !bytes.Contains(b, []byte("旧内容")) {
		t.Fatalf("snapshot mismatch %s %s", a, b)
	}
	projectPath := "/user/project/" + fmt.Sprint(project["id"])
	call(u, "DELETE", projectPath, nil, true)
	if os.Getenv("EASYTV_LAB_PURGE") == "fresh-fixtures-only" {
		preview := call(u, "GET", projectPath+"/purge-preview", nil, true)
		if preview["blocked"] != true {
			t.Fatal("project with linked publication not blocked", preview)
		}
	}
	frozen, _ := json.Marshal(call(nil, "GET", path+"/process", nil, true))
	if !bytes.Equal(a, frozen) {
		t.Fatal("public process changed after source project was moved to trash")
	}
	clone := call(u, "POST", "/user"+path+"/clone", nil, true)
	cloneView := call(u, "GET", "/user/canvas/"+fmt.Sprint(clone["canvas_id"]), nil, true)
	graph, _ := json.Marshal(cloneView["graph"])
	if !bytes.Contains(graph, []byte("旧内容")) || bytes.Contains(graph, []byte("assetId")) {
		t.Fatal("clone lost its public snapshot or revealed private asset IDs")
	}
	call(u, "POST", projectPath+"/restore", nil, true)
	call(u, "PUT", "/user"+path, obj{"status": 2}, true)
	call(nil, "GET", path+"/process", nil, false)
	call(u, "POST", "/user"+path+"/clone", nil, false)
	t.Log("passed process and clone after source edit, project trash, restore and unlisting")
	summary := call(u, "GET", "/user/asset/storage-summary", nil, true)
	if summary["tracked_bytes"].(float64) < float64(len(video)+len(raw)) {
		t.Fatal("insufficient tracked bytes", summary)
	}
	report := call(admin, "GET", "/admin/asset/reconciliation?page=1&page_size=20", nil, true)
	t.Logf("tracked=%v unresolved=%v unverified=%v", summary["tracked_bytes"], report["unresolved"], report["unverified"])
}

func checkLabImageEdit(t *testing.T, data []byte, prompt string) {
	t.Helper()
	const output = "bGFi"
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/images/edits" {
			http.NotFound(w, r)
			return
		}
		file, _, err := r.FormFile("image")
		if err != nil {
			http.Error(w, "missing reference", http.StatusBadRequest)
			return
		}
		defer file.Close()
		got, err := io.ReadAll(file)
		if err != nil || !bytes.Equal(got, data) || r.FormValue("prompt") != prompt {
			http.Error(w, "invalid reference", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":[{"b64_json":"%s"}]}`, output)
	}))
	defer gateway.Close()
	p := providers.NewEasyAPIProvider(gateway.URL, "lab-only", nil)
	_, b64, err := p.EditImage("gpt-image-1", prompt, "1024x1024", "", []providers.ImageFile{{Name: "ref.png", Data: data}}, nil, nil)
	if err != nil || b64 != output {
		t.Fatalf("lab image edit did not consume the restored canvas reference: %v", err)
	}
}

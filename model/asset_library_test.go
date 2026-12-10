package model

import "testing"

func TestLibrarySourcesBuckets(t *testing.T) {
	generated := LibrarySources(AssetSourceGenerated)
	if len(generated) != 2 || generated[0] != AssetSourceGenerated || generated[1] != AssetSourceCompose {
		t.Fatalf("生成历史 = %v", generated)
	}
	upload := LibrarySources(AssetSourceUpload)
	if len(upload) != 2 || upload[0] != AssetSourceUpload || upload[1] != AssetSourceImport {
		t.Fatalf("上传 = %v", upload)
	}
	if got := LibrarySources(AssetSourceMedia); got != nil {
		t.Fatalf("加工文件不应扩成桶: %v", got)
	}
	if got := LibrarySources(""); got != nil {
		t.Fatalf("空来源不应扩成桶: %v", got)
	}
}

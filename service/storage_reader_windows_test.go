package service

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"easytv-api/model"
)

// Windows 本地预览使用不共享删除权限的读句柄。只占用新建的临时样本。
func TestDeleteMatrixLocalPreview(t *testing.T) {
	t.Setenv("ASSET_PURGE_DISABLED", "false")
	for _, mode := range []string{"released", "changed", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			const key, content = "preview.png", "fixture-A"
			dir := t.TempDir()
			path := filepath.Join(dir, key)
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			f := model.NewStorageFile("local", dir, "", key)
			f.Size, f.Checksum, f.State = int64(len(content)), testPurgeDigest(content), model.FilePurgePending
			reader, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				time.Sleep(45 * time.Millisecond)
				var update error
				switch mode {
				case "changed":
					update = os.WriteFile(path, []byte("fixture-B"), 0600)
				case "cancelled":
					cancel()
				}
				done <- errors.Join(update, reader.Close())
			}()
			err = removeVerifiedLocal(ctx, f, key)
			if e := <-done; e != nil {
				t.Fatal(e)
			}
			got, readErr := os.ReadFile(path)
			switch mode {
			case "released":
				if err != nil || !errors.Is(readErr, fs.ErrNotExist) {
					t.Fatalf("short preview blocked removal: %v, read=%v", err, readErr)
				}
			case "changed":
				if !errors.Is(err, model.CheckChanged) || readErr != nil || string(got) != "fixture-B" {
					t.Fatalf("replacement not protected: %v read=%v", err, readErr)
				}
			case "cancelled":
				if !errors.Is(err, context.Canceled) || readErr != nil || string(got) != content {
					t.Fatalf("cancellation lost: %v read=%v", err, readErr)
				}
			}
		})
	}
}

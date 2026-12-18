package service

import (
	"context"
	"encoding/binary"
	"math"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

// Decode the result and measure the two source tones separately. Checking
// only the presence of an audio stream would also pass with silent padding.
func TestComposePreservesBothQueuedAudioSources(t *testing.T) {
	for _, bin := range []string{FFmpegBin(), FFprobeBin()} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip("requires ffmpeg and ffprobe")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	oldDB, oldDir := model.DB, UploadDir
	m := mockDB(t)
	t.Cleanup(func() { model.SwapDBForTest(oldDB); UploadDir = oldDir })
	UploadDir = t.TempDir()
	for name, filter := range map[string]string{
		"clip.mp4":  "color=c=blue:s=320x240:d=2",
		"voice.wav": "sine=frequency=440:duration=1.5",
		"music.wav": "sine=frequency=880:duration=2",
	} {
		if out, err := RunFFmpeg(ctx, "-f", "lavfi", "-i", filter, filepath.Join(UploadDir, name)); err != nil {
			t.Fatalf("generate %s: %v %s", name, err, LastLine(out))
		}
	}
	j := model.ComposeJob{UserId: 8, Clips: `[{"asset_id":1,"voice_asset_id":2}]`, BgmAssetId: 3, BgmVolume: 0.5}
	m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN ").WithArgs(1, 2, 3).WillReturnRows(
		sqlmock.NewRows([]string{"id", "user_id", "team_id", "type", "url"}).
			AddRow(1, 8, 0, "video", "/upload/clip.mp4").
			AddRow(2, 8, 0, "audio", "/upload/voice.wav").
			AddRow(3, 8, 0, "audio", "/upload/music.wav"))
	clips, music, err := queuedComposeInputs(&j)
	if err != nil {
		t.Fatal(err)
	}
	cache := model.GetAllSettings()
	for _, key := range []string{"ComposeFontFile", "ComposeSubtitleFont"} {
		if _, cached := cache[key]; !cached {
			m.ExpectQuery("SELECT .* FROM .setting.").WithArgs(key).WillReturnRows(
				sqlmock.NewRows([]string{"key", "value"}).AddRow(key, ""))
		}
	}
	out, err := renderCompose(ctx, t.TempDir(), clips, renderOptions{BgmUrl: music, BgmVolume: j.BgmVolume, Preview: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	const rate = 8000
	pcm, err := exec.CommandContext(ctx, FFmpegBin(), "-v", "error", "-i", out.Path, "-ss", "0.4", "-t", "0.8", "-vn", "-ac", "1", "-ar", "8000", "-f", "s16le", "pipe:1").Output()
	if err != nil || len(pcm) < rate {
		t.Fatalf("missing mixed audio: %d bytes, %v", len(pcm), err)
	}
	for _, hz := range []float64{440, 880} {
		var x, y float64
		for i := 0; i < len(pcm)/2; i++ {
			sample := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:])))
			angle := 2 * math.Pi * hz * float64(i) / rate
			x += sample * math.Cos(angle)
			y += sample * math.Sin(angle)
		}
		amplitude := 4 * math.Hypot(x, y) / float64(len(pcm))
		if amplitude < 40 {
			t.Fatalf("missing %.0f Hz audio source (amplitude %.2f)", hz, amplitude)
		}
		t.Logf("%.0f Hz amplitude %.2f", hz, amplitude)
	}
}

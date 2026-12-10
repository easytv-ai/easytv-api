package service

import (
	"encoding/binary"
	"testing"
)

func TestMP4DurationSeconds(t *testing.T) {
	mvhd := make([]byte, 20)
	binary.BigEndian.PutUint32(mvhd[12:16], 1000)
	binary.BigEndian.PutUint32(mvhd[16:20], 3040)
	data := mp4Box("ftyp", []byte("isom"))
	data = append(data, mp4Box("moov", mp4Box("mvhd", mvhd))...)
	if got := mp4DurationSeconds(data); got < 3.03 || got > 3.05 {
		t.Fatalf("时长应是 3.04 秒，得到 %v", got)
	}
	if got := mp4DurationSeconds(data[:len(data)-4]); got != 0 {
		t.Fatalf("不完整的盒子不能猜时长，得到 %v", got)
	}
}

func mp4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"os/exec"
	"testing"
)

func wavFixture(seconds int) []byte {
	pcm := make([]byte, seconds*16000*2)
	out := new(bytes.Buffer)
	out.WriteString("RIFF")
	_ = binary.Write(out, binary.LittleEndian, uint32(36+len(pcm)))
	out.WriteString("WAVEfmt ")
	for _, value := range []interface{}{uint32(16), uint16(1), uint16(1), uint32(16000), uint32(32000), uint16(2), uint16(16)} {
		_ = binary.Write(out, binary.LittleEndian, value)
	}
	out.WriteString("data")
	_ = binary.Write(out, binary.LittleEndian, uint32(len(pcm)))
	out.Write(pcm)
	return out.Bytes()
}
func TestMediaExtractAudioBoundsAndCancellation(t *testing.T) {
	binary, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required for media extraction tests")
	}
	data, err := extractAudio(context.Background(), binary, wavFixture(1))
	if err != nil || len(data) < 32000 {
		t.Fatalf("extracted bytes=%d err=%v", len(data), err)
	}
	if _, err = extractAudio(context.Background(), binary, []byte("not media")); err == nil {
		t.Fatal("corrupt media accepted")
	}
	if _, err = extractAudio(context.Background(), binary, wavFixture(61)); err == nil {
		t.Fatal("long audio silently truncated")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = extractAudio(ctx, binary, wavFixture(1)); err == nil {
		t.Fatal("cancelled extraction succeeded")
	}
}
func TestMediaOutputAndBackendBindingsAreBounded(t *testing.T) {
	buffer := &limitedBuffer{maximum: 4}
	if _, err := buffer.Write([]byte("hello")); err == nil {
		t.Fatal("unbounded process output")
	}
	if _, err := (Config{}).binding("observe"); err == nil {
		t.Fatal("unconfigured media models accepted")
	}
	for _, seconds := range []int{0, -1, 21} {
		if _, err := (Config{RecordingSeconds: seconds}).binding("record"); err == nil {
			t.Fatal("recording was implicitly enabled or unbounded")
		}
	}
	if _, err := (Config{}).binding("snapshot"); err != nil {
		t.Fatal(err)
	}
	if _, err := (Config{}).binding("transcribe"); err == nil {
		t.Fatal("unconfigured transcriber accepted")
	}
}

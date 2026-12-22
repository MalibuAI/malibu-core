package router

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestAudioFileSecondsWAV(t *testing.T) {
	wav := testWAV(2.5)
	// Metadata after the audio is not audio; other trailing bytes are.
	meta := append(append([]byte{}, wav...), "LIST\x04\x00\x00\x00INFO"...)
	junk := append(append([]byte{}, wav...), make([]byte, 16_000)...)
	streamed := append([]byte{}, wav...)
	copy(streamed[40:], "\xff\xff\xff\xff")
	compressed := append([]byte{}, wav...)
	compressed[20] = 2
	align := append([]byte{}, wav...)
	align[32] = 4
	for name, tc := range map[string]struct {
		file []byte
		want int64
		bad  bool
	}{
		"plain": {wav, 3, false}, "metadata": {meta, 3, false}, "junk": {junk, 4, false}, "streamed": {streamed, 3, false},
		"compressed": {compressed, 0, false}, "wrong alignment": {align, 0, true}, "cut": {wav[:20], 0, true},
	} {
		if got, err := audioFileSeconds(tc.file, "wav"); got != tc.want || (err != nil) != tc.bad {
			t.Errorf("%s: %d %v, want %d", name, got, err, tc.want)
		}
	}
}

// TestAudioFileSecondsFrames counts frames made here, so it needs no encoder.
func TestAudioFileSecondsFrames(t *testing.T) {
	// 128 kbit/s MPEG-1 layer III at 44.1 kHz: 417 bytes, 1152 samples.
	mp3 := bytes.Repeat(append([]byte{0xFF, 0xFB, 0x90, 0}, make([]byte, 413)...), 100)
	// ADTS at 44.1 kHz: 32 bytes, 1024 samples.
	aac := bytes.Repeat(append([]byte{0xFF, 0xF1, 0x50, 0x80, 0x04, 0, 0}, make([]byte, 25)...), 100)
	for name, tc := range map[string]struct {
		file []byte
		ext  string
		want int64
	}{
		"mp3": {mp3, "mp3", 3}, "tagged mp3": {append([]byte("ID3\x04\x00\x00\x00\x00\x00\x02xx"), mp3...), "mp3", 3},
		"mp3 with a hidden tail": {append(append([]byte{}, mp3...), "OggSxxxx"...), "mp3", 0},
		"aac":                    {aac, "aac", 3}, "broken aac": {append(append([]byte{}, aac...), make([]byte, 9)...), "aac", 0},
	} {
		if got, err := audioFileSeconds(tc.file, tc.ext); got != tc.want || err != nil {
			t.Errorf("%s: %d %v, want %d", name, got, err, tc.want)
		}
	}
}

// TestAudioFileSecondsReal checks the readers against files of a real encoder.
func TestAudioFileSecondsReal(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	dir := t.TempDir()
	for name, tc := range map[string]struct {
		args []string
		want int64
	}{
		"a.wav": {nil, 8}, "b.wav": {[]string{"-c:a", "pcm_s24le"}, 8}, "c.wav": {[]string{"-c:a", "adpcm_ms"}, 0},
		"a.mp3": {nil, 8}, "b.mp3": {[]string{"-ar", "22050", "-b:a", "32k"}, 8}, "a.aac": {nil, 8},
		// Their headers can state any length.
		"a.flac": {nil, 0}, "a.m4a": {nil, 0}, "a.ogg": {[]string{"-c:a", "libopus"}, 0},
	} {
		path := filepath.Join(dir, name)
		cmd := append([]string{"-v", "error", "-f", "lavfi", "-i", "sine=duration=7.5"}, tc.args...)
		if out, err := exec.Command(ffmpeg, append(cmd, path)...).CombinedOutput(); err != nil {
			t.Logf("%s: encoder not available: %s", name, out)
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := audioFileSeconds(b, filepath.Ext(name)[1:]); got != tc.want || err != nil {
			t.Errorf("%s: %d s %v, want %d", name, got, err, tc.want)
		}
	}
}

func FuzzAudioFileSeconds(f *testing.F) {
	for _, ext := range []string{"wav", "mp3", "aac"} {
		f.Add(testWAV(0.01), ext)
	}
	f.Add([]byte("\xff\xfb\x90\x00"), "mp3")
	f.Add([]byte("\xff\xf1\x50\x80\x01\x00\x00"), "aac")
	f.Fuzz(func(t *testing.T, b []byte, ext string) {
		if s, _ := audioFileSeconds(b, ext); s < 0 {
			t.Fatalf("negative length %d", s)
		}
	})
}

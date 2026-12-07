package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestWriteFailedFileReport(t *testing.T) {
	t.Run("reports failures in path order", func(t *testing.T) {
		var output bytes.Buffer
		writeFailedFileReport(&output, []failedFile{
			{path: "/videos/zeta.mp4", err: errors.New("encoder exited")},
			{path: "/videos/alpha.mkv", err: errors.New("invalid data")},
		})

		const want = "Final report: 2 file(s) failed:\n" +
			"- /videos/alpha.mkv: invalid data\n" +
			"- /videos/zeta.mp4: encoder exited\n"
		if output.String() != want {
			t.Fatalf("unexpected report:\n%s\nwant:\n%s", output.String(), want)
		}
	})

	t.Run("reports successful completion", func(t *testing.T) {
		var output bytes.Buffer
		writeFailedFileReport(&output, nil)

		const want = "Final report: no files failed.\n"
		if output.String() != want {
			t.Fatalf("unexpected report: %q, want %q", output.String(), want)
		}
	})
}

func TestMergeMixedResolution(t *testing.T) {
	root, group := newMergeTestGroup(t)
	first := filepath.Join(group, "01.mp4")
	second := filepath.Join(group, "02.mp4")
	runFFmpeg(t, "-f", "lavfi", "-i", "color=red:size=320x240:rate=30",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "1",
		"-c:v", "libx264", "-c:a", "aac", first)
	runFFmpeg(t, "-f", "lavfi", "-i", "color=blue:size=640x360:rate=30",
		"-t", "1", "-c:v", "libx264", second)

	if err := os.WriteFile(filepath.Join(group, "README"), []byte("unrelated file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(first, 0o600); err != nil {
		t.Fatal(err)
	}

	dispatchAndWait(root, &CliConfig{
		MergeFiles: true, TargetCodec: CodecHEVC, MaxConcurrency: 1,
		MaxResolution: MaxResolution{Width: 640, Height: 360}, MaxFps: 30,
	})
	if _, err := os.Stat(second); !os.IsNotExist(err) {
		t.Fatalf("merged source is still present: %v", err)
	}

	output, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	if output.Mode().Perm() != 0o600 {
		t.Fatalf("output permissions = %o, want 600", output.Mode().Perm())
	}

	for _, segment := range []struct {
		time string
		red  bool
	}{{"0.5", true}, {"1.5", false}} {
		pixel := runFFmpeg(t, "-ss", segment.time, "-i", first, "-frames:v", "1",
			"-vf", "crop=2:2,scale=1:1,format=rgb24", "-f", "rawvideo", "-")
		if len(pixel) != 3 || (segment.red && pixel[0] < 200) || (!segment.red && pixel[2] < 200) {
			t.Fatalf("unexpected pixel at %ss: %v", segment.time, pixel)
		}

		audio := runFFmpeg(t, "-ss", segment.time, "-i", first, "-t", "0.1", "-f", "s16le", "-")
		var peak int
		for i := 0; i+1 < len(audio); i += 2 {
			sample := int(int16(binary.LittleEndian.Uint16(audio[i:])))
			peak = max(peak, sample, -sample)
		}
		if len(audio) == 0 || (segment.red && peak < 500) || (!segment.red && peak > 20) {
			t.Fatalf("unexpected audio at %ss: %d bytes, peak %d", segment.time, len(audio), peak)
		}
	}
}

func TestMergeKeepsSingleFrameAV1(t *testing.T) {
	root, group := newMergeTestGroup(t)
	first := filepath.Join(group, "01.mp4")
	second := filepath.Join(group, "02.mp4")
	runFFmpeg(t, "-f", "lavfi", "-i", "color=red:size=320x240:rate=30",
		"-frames:v", "1", "-c:v", "libx264", first)
	runFFmpeg(t, "-f", "lavfi", "-i", "color=blue:size=640x360:rate=30",
		"-t", "1", "-c:v", "libx264", second)

	dispatchAndWait(root, &CliConfig{
		MergeFiles: true, TargetCodec: CodecAV1, MaxConcurrency: 1,
		MaxResolution: MaxResolution{Width: 640, Height: 360}, MaxFps: 30,
	})
	if _, err := os.Stat(second); !os.IsNotExist(err) {
		t.Fatalf("merged source is still present: %v", err)
	}
	pixels := runFFmpeg(t, "-xerror", "-i", first, "-vf", "crop=2:2,scale=1:1,format=rgb24",
		"-f", "rawvideo", "-")
	if len(pixels) < 6 || pixels[0] < 200 || pixels[len(pixels)-1] < 200 {
		t.Fatalf("expected red first frame followed by blue video, got %d bytes: %.6v", len(pixels), pixels)
	}
}

func TestMergePreservesSourcesWhenMKVIsTruncated(t *testing.T) {
	root, group := newMergeTestGroup(t)
	first := filepath.Join(group, "01.mkv")
	second := filepath.Join(group, "02.mkv")
	for _, file := range []string{first, second} {
		runFFmpeg(t, "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=30",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "4",
			"-c:v", "libx264", "-c:a", "aac", file)
	}
	info, err := os.Stat(second)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(second, info.Size()/2); err != nil {
		t.Fatal(err)
	}

	files := []string{first, second}
	var hashes [][sha256.Size]byte
	for _, file := range files {
		hashes = append(hashes, fileHash(t, file))
	}
	dispatchAndWait(root, &CliConfig{
		MergeFiles: true, TargetCodec: CodecHEVC, MaxConcurrency: 1,
		MaxResolution: MaxResolution{Width: 640, Height: 360}, MaxFps: 30,
	})
	for i, file := range files {
		if got := fileHash(t, file); got != hashes[i] {
			t.Errorf("source changed: %s", file)
		}
	}
}

func newMergeTestGroup(t *testing.T) (string, string) {
	t.Helper()
	if _, err := os.Stat("/dev/dri/renderD128"); err != nil {
		t.Skip("VAAPI render device unavailable")
	}
	root := t.TempDir()
	group := filepath.Join(root, "group")
	if err := os.Mkdir(group, 0o755); err != nil {
		t.Fatal(err)
	}
	return root, group
}

func fileHash(t *testing.T, path string) [sha256.Size]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

func runFFmpeg(t *testing.T, args ...string) []byte {
	t.Helper()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "ffmpeg", append([]string{"-v", "error"}, args...)...)
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffmpeg %v: %v (%s)", args, err, stderr.String())
	}
	return output
}

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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

	checkMP4VideoEntry(t, first, "hvc1")
	checkHEVCHeaders(t, first, 640, 360)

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

func TestTranscode1080p45HEVCMP4(t *testing.T) {
	root, _ := newMergeTestGroup(t)
	root = filepath.Join(root, " 'test|clips' ")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "1080p45.mp4")
	runFFmpeg(t, "-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=45",
		"-f", "lavfi", "-i", "sine=sample_rate=44100", "-t", "1",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", file)

	dispatchAndWait(root, &CliConfig{
		TargetCodec: CodecHEVC, MaxConcurrency: 1,
		MaxResolution: MaxResolution{Width: 1920, Height: 1080}, MaxFps: 45,
	})

	checkMP4VideoEntry(t, file, "hvc1")
	checkHEVCHeaders(t, file, 1920, 1080)
}

func TestTranscodeHEVCMP4PreservesVariableFrameTiming(t *testing.T) {
	root, _ := newMergeTestGroup(t)
	file := filepath.Join(root, "variable.mp4")
	runFFmpeg(t, "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=30:duration=1",
		"-vf", `settb=1/600,select=not(eq(mod(n\,5)\,2)),setpts=PTS+3*mod(N\,2)`,
		"-enc_time_base:v", "filter", "-fps_mode", "vfr", "-c:v", "libx264", "-bf", "0", file)
	packetTimes := func() []string {
		cmd := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-select_streams", "v:0",
			"-show_entries", "packet=pts_time", "-of", "csv=p=0", file)
		times, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		pts := strings.Fields(string(times))
		slices.Sort(pts)
		return pts
	}
	before := packetTimes()
	if !slices.Contains(before, "0.038333") {
		t.Fatalf("fixture is missing the off-grid timestamp: %v", before)
	}

	dispatchAndWait(root, &CliConfig{TargetCodec: CodecHEVC, MaxConcurrency: 1, MaxFps: 60})
	checkMP4VideoEntry(t, file, "hvc1")
	if after := packetTimes(); !slices.Equal(before, after) {
		t.Fatalf("video packet times changed\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestRepairMatchingHEVCMP4WithoutEncoding(t *testing.T) {
	raw := runFFmpeg(t, "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25:duration=1",
		"-c:v", "libx265", "-x265-params", "repeat-headers=1:keyint=12:pools=1:frame-threads=1:log-level=error",
		"-bf", "0", "-f", "hevc", "-")
	vpsPrefix := []byte{0, 0, 0, 1, 0x40}
	spsPrefix := []byte{0, 0, 0, 1, 0x42}
	_, sets, found := bytes.Cut(raw, vpsPrefix)
	toSPS := bytes.Index(sets, spsPrefix)
	toNextVPS := bytes.Index(sets, vpsPrefix)
	if !found || toSPS < 0 || toNextVPS < 0 {
		t.Fatal("fixture needs two keyframes with VPS and SPS")
	}
	secondVPS := len(raw) - len(sets) + toNextVPS
	firstVPS := len(raw) - len(sets) - len(vpsPrefix)
	raw = slices.Concat(raw[:secondVPS], raw[firstVPS:len(raw)-len(sets)+toSPS], raw[secondVPS:])
	rawFile := filepath.Join(t.TempDir(), "duplicate.h265")
	if err := os.WriteFile(rawFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fractional edit", "fragment-local base", "base before moov"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			file := filepath.Join(root, "input.mp4")
			if name == "fractional edit" {
				trimInput := filepath.Join(t.TempDir(), "untrimmed.mp4")
				runFFmpeg(t, "-r", "25", "-i", rawFile, "-c:v", "copy", "-tag:v", "hev1",
					"-video_track_timescale", "24000", trimInput)
				runFFmpeg(t, "-display_hflip", "-itsoffset", "0.010458333", "-i", trimInput,
					"-f", "lavfi", "-i", "sine=sample_rate=44100:duration=1",
					"-c:v", "copy", "-tag:v", "hev1", "-video_track_timescale", "24000",
					"-movie_timescale", "24000", "-c:a", "aac", file)
			} else {
				runFFmpeg(t, "-y", "-r", "25", "-i", rawFile,
					"-c:v", "copy", "-tag:v", "hev1", "-movflags", "+empty_moov+frag_keyframe", file)
				emptyHEVCConfig(t, file, name == "base before moov")
			}
			checkHEVCRepair(t, root, file, name == "fractional edit")
		})
	}
}

func emptyHEVCConfig(t *testing.T, file string, crossingBase bool) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	config := bytes.Index(data, []byte("hvcC")) - 4
	if config < 0 || config+31 > len(data) {
		t.Fatal("fixture must have an hvcC box")
	}
	size := int(binary.BigEndian.Uint32(data[config:]))
	if size < 39 || config+size > len(data) {
		t.Fatal("fixture needs room for hvcC and free boxes")
	}
	binary.BigEndian.PutUint32(data[config:], 31)
	data[config+30] = 0
	binary.BigEndian.PutUint32(data[config+31:], uint32(size-31))
	copy(data[config+35:], "free")
	if crossingBase {
		// Keep the last run's sample position but anchor it before moov.
		tfhd := bytes.LastIndex(data, []byte("tfhd")) + 4
		trun := bytes.LastIndex(data, []byte("trun")) + 4
		if tfhd < 4 || trun < tfhd || tfhd+16 > len(data) || trun+12 > len(data) ||
			data[tfhd+3]&1 == 0 || data[trun+3]&1 == 0 {
			t.Fatal("fixture needs an explicit fragment base and run offset")
		}
		base := binary.BigEndian.Uint64(data[tfhd+8:])
		offset := int32(binary.BigEndian.Uint32(data[trun+8:]))
		binary.BigEndian.PutUint64(data[tfhd+8:], 8)
		binary.BigEndian.PutUint32(data[trun+8:], uint32(int64(base)+int64(offset)-8))
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRepairHVC1WithUncroppedSPS(t *testing.T) {
	t.Run("four-byte lengths", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "padded.mp4")
		runFFmpeg(t, "-f", "lavfi", "-i", "testsrc2=size=320x248:rate=10:duration=1",
			"-c:v", "libx265", "-x265-params", "pools=1:frame-threads=1:log-level=error",
			"-tag:v", "hvc1", "-movflags", "+faststart", file)
		checkRepairUncroppedHVC1(t, file, 320, 248, 3)
	})
	t.Run("two-byte lengths in fragmented MP4", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "padded.mp4")
		data, err := os.ReadFile("testdata/hevc-length2.mp4")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		checkRepairUncroppedHVC1(t, file, 160, 96, 1)
	})
}

func checkRepairUncroppedHVC1(t *testing.T, file string, width, height int, lengthSizeMinusOne byte) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(file)
	conf := &CliConfig{TargetCodec: CodecHEVC, SkipCodecs: []Codec{CodecH265}, MaxConcurrency: 1}
	original := fileHash(t, file)
	dispatchAndWait(root, conf)
	if fileHash(t, file) != original {
		t.Fatal("scan rewrote a compatible hvc1 file")
	}
	description := bytes.Index(data, []byte("stsd"))
	if description < 0 || description+16+32 > len(data) {
		t.Fatal("fixture needs a visual sample entry")
	}
	entry := data[description+16:]
	if !bytes.HasPrefix(entry, []byte("hvc1")) || int(binary.BigEndian.Uint16(entry[30:])) != height {
		t.Fatalf("fixture needs a %d-pixel hvc1 sample entry", height)
	}
	binary.BigEndian.PutUint16(entry[30:], uint16(height-8))
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	crop := fmt.Sprintf("crop=%d:%d:0:0", width, height-8)
	before := runFFmpeg(t, "-xerror", "-i", file, "-vf", crop, "-f", "framehash", "-")
	dispatchAndWait(root, conf)
	checkHEVCHeaders(t, file, width, height-8)
	after := runFFmpeg(t, "-xerror", "-i", file, "-f", "framehash", "-")
	if !bytes.Equal(before, after) {
		t.Fatal("repair changed the visible video")
	}
	data, err = os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	config := bytes.Index(data, []byte("hvcC"))
	if config < 0 || config+25 >= len(data) || data[config+25]&3 != lengthSizeMinusOne {
		t.Fatalf("repair changed the fixture's %d-byte NAL length fields", lengthSizeMinusOne+1)
	}
}

func checkHEVCRepair(t *testing.T, root, file string, fractionalEdit bool) {
	t.Helper()
	frameHashes := func() []byte {
		return runFFmpeg(t, "-xerror", "-i", file, "-map", "0:v", "-map", "0:a?", "-f", "framehash", "-")
	}
	packetInfo := func() []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-show_entries",
			"stream=index,time_base,start_pts:stream_side_data=displaymatrix:packet=stream_index,pts,dts,duration",
			"-of", "compact", file)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before, beforePackets := frameHashes(), packetInfo()
	if fractionalEdit && (!bytes.Contains(beforePackets, []byte("-65536")) ||
		!bytes.Contains(beforePackets, []byte("time_base=1/24000|start_pts=251")) ||
		!bytes.Contains(beforePackets, []byte("pts=23291|dts=23291|duration=709"))) {
		t.Fatalf("fixture needs a flipped track and fractional edit with a shortened final video packet")
	}
	original := fileHash(t, file)
	dispatchAndWait(root, &CliConfig{TargetCodec: CodecAV1, SkipCodecs: []Codec{CodecH265}, MaxConcurrency: 1})
	if fileHash(t, file) != original {
		t.Fatal("scan with an AV1 target rewrote a skipped HEVC source")
	}
	conf := &CliConfig{TargetCodec: CodecHEVC, MaxConcurrency: 1, MaxFps: 60}

	dispatchAndWait(root, conf)
	checkMP4VideoEntry(t, file, "hvc1")
	checkHEVCHeaders(t, file, 320, 240)
	if !bytes.Equal(before, frameHashes()) {
		t.Fatal("repair changed decoded video or audio")
	}
	if !bytes.Equal(beforePackets, packetInfo()) {
		t.Fatal("repair changed packet timing or display metadata")
	}
	repaired := fileHash(t, file)
	dispatchAndWait(root, conf)
	if fileHash(t, file) != repaired {
		t.Fatal("second scan rewrote an already compatible HEVC MP4")
	}
}

func checkHEVCHeaders(t *testing.T, file string, width, height int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-v", "info", "-xerror", "-i", file,
		"-map", "0:v:0", "-c:v", "copy", "-bsf:v", "trace_headers", "-f", "null", "-")
	trace, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("trace HEVC headers: %v\n%s", err, trace)
	}
	config, samples, ok := bytes.Cut(trace, []byte("Packet:"))
	for _, name := range []string{"Video Parameter Set", "Sequence Parameter Set", "Picture Parameter Set"} {
		if !ok || !bytes.Contains(config, []byte(name)) || bytes.Contains(samples, []byte(name)) {
			t.Fatalf("expected %s only in hvcC configuration", name)
		}
	}

	decoded := runFFmpeg(t, "-xerror", "-i", file, "-map", "0:v:0", "-frames:v", "1", "-f", "framehash", "-")
	if !bytes.Contains(decoded, fmt.Appendf(nil, "#dimensions 0: %dx%d\n", width, height)) {
		t.Fatalf("expected decoded frame dimensions %dx%d, got:\n%s", width, height, decoded)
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
	checkMP4VideoEntry(t, first, "av01")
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

func checkMP4VideoEntry(t *testing.T, file, tag string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-select_streams", "v",
		"-show_entries", "stream=index,codec_tag_string,extradata_size", "-of", "json", file)
	data, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var probe struct {
		Streams []struct {
			Index     int
			Tag       string `json:"codec_tag_string"`
			ExtraSize int    `json:"extradata_size"`
		}
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		t.Fatal(err)
	}
	if len(probe.Streams) != 1 || probe.Streams[0].Index != 0 || probe.Streams[0].Tag != tag || probe.Streams[0].ExtraSize <= 0 {
		t.Fatalf("expected MP4 video track 0 with %s and codec configuration, got %s", tag, data)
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

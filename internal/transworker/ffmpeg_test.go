package transworker

import (
	"os"
	"os/exec"
	"path"
	"strings"
	"testing"

	ffmpeg "github.com/u2takey/ffmpeg-go"
)

func TestTargetEncoder(t *testing.T) {
	if got := targetEncoder(CodecAV1); got != "av1_vaapi" {
		t.Errorf("targetEncoder(av1) = %q", got)
	}
	if got := targetEncoder(CodecHEVC); got != "hevc_vaapi" {
		t.Errorf("targetEncoder(hevc) = %q", got)
	}
}

func TestMonoFileFFOutputMapsVideoFirst(t *testing.T) {
	for _, filtered := range []bool{false, true} {
		t.Run(map[bool]string{false: "unfiltered", true: "filtered"}[filtered], func(t *testing.T) {
			inputKwargs := ffmpeg.KwArgs{}
			if filtered {
				inputKwargs["init_hw_device"] = "vaapi=gpu:/dev/dri/renderD128"
			}
			input := ffmpeg.Input("input.mp4", inputKwargs)
			if filtered {
				input = input.Filter("fps", ffmpeg.Args{"fps=30"})
			}
			args := monoFileFFOutput(t.Context(), input, "output.mp4", 60, 3000000, filtered, CodecHEVC).Compile().Args
			var maps []string
			for i, arg := range args[:len(args)-1] {
				if arg == "-map" {
					maps = append(maps, args[i+1])
				}
			}
			if len(maps) == 0 || strings.Contains(maps[0], ":a") || strings.Contains(maps[0], ":s") {
				t.Fatalf("video is not the first mapped stream: %v", maps)
			}
			if !filtered && maps[0] != "0:v:0" {
				t.Fatalf("unfiltered video map = %q, want 0:v:0", maps[0])
			}
			if count := strings.Count(strings.Join(args, " "), "0:v:0"); count != btoi(!filtered) {
				t.Fatalf("source video map count = %d, want %d: %v", count, btoi(!filtered), args)
			}
			if strings.Contains(strings.Join(args, " "), "scale_vaapi") {
				t.Fatalf("unexpected software-to-VAAPI scaler in output command: %v", args)
			}
			tagIndex := -1
			for i, arg := range args {
				if arg == "-tag:v" {
					tagIndex = i
					break
				}
			}
			if tagIndex < 0 || tagIndex+1 >= len(args) || args[tagIndex+1] != "hvc1" {
				t.Fatalf("HEVC MP4 tag missing: %v", args)
			}
		})
	}
}

func TestMonoFileFFInputUsesSoftwareUploadForHEVC(t *testing.T) {
	input, filtered := monoFileFFInput("input.mp4", 0, MaxResolution{}, CodecHEVC)
	if !filtered {
		t.Fatal("HEVC input should use the filtered upload path")
	}

	args := monoFileFFOutput(t.Context(), input, "output.mp4", 60, 3000000, filtered, CodecHEVC).Compile().Args
	command := strings.Join(args, " ")
	for _, want := range []string{"-filter_hw_device gpu", "-init_hw_device vaapi=gpu:/dev/dri/renderD128", "-reinit_filter:v:0 0", "format=nv12", "hwupload", "-c:v hevc_vaapi"} {
		if !strings.Contains(command, want) {
			t.Fatalf("HEVC command missing %q: %v", want, args)
		}
	}
	initIndex := strings.Index(command, "-init_hw_device vaapi=gpu:/dev/dri/renderD128")
	filterDeviceIndex := strings.Index(command, "-filter_hw_device gpu")
	if initIndex < 0 || filterDeviceIndex < initIndex {
		t.Fatalf("filter device selected before initialization: %v", args)
	}
	for _, unwanted := range []string{"-hwaccel_output_format", "scale_vaapi", "0:v:0"} {
		if strings.Contains(command, unwanted) {
			t.Fatalf("HEVC command contains unwanted %q: %v", unwanted, args)
		}
	}
}

func btoi(value bool) int {
	if value {
		return 1
	}
	return 0
}

func TestGlobalQualityFor(t *testing.T) {
	tests := []struct {
		codec Codec
		level TargetQualityLevel
		want  int
	}{
		{CodecAV1, TargetQualityLow, 100},
		{CodecAV1, TargetQualityMedium, 60},
		{CodecAV1, TargetQualityHigh, 40},
		{CodecHEVC, TargetQualityLow, 36},
		{CodecHEVC, TargetQualityMedium, 28},
		{CodecHEVC, TargetQualityHigh, 20},
	}
	for _, test := range tests {
		if got := globalQualityFor(test.codec, test.level); got != test.want {
			t.Errorf("globalQualityFor(%q, %d) = %d, want %d", test.codec, test.level, got, test.want)
		}
	}
}

func TestMaxBitrateForQualityLevel(t *testing.T) {
	tests := []struct {
		name        string
		info        VideoInfo
		level       TargetQualityLevel
		minExpected uint // in bps
		maxExpected uint // in bps
	}{
		{
			name:        "4K Low",
			info:        VideoInfo{Width: 3840, Height: 2160},
			level:       TargetQualityLow,
			minExpected: 2000000,
			maxExpected: 2100000,
		},
		{
			name:        "1080p Medium",
			info:        VideoInfo{Width: 1920, Height: 1080},
			level:       TargetQualityMedium,
			minExpected: 2500000,
			maxExpected: 2700000,
		},
		{
			name:        "720p High",
			info:        VideoInfo{Width: 1280, Height: 720},
			level:       TargetQualityHigh,
			minExpected: 3300000,
			maxExpected: 3500000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := maxBitrateForQualityLevel(tt.info, tt.level)
			if got < tt.minExpected || got > tt.maxExpected {
				t.Errorf("maxBitrateForQualityLevel() = %v, want between %v and %v", got, tt.minExpected, tt.maxExpected)
			}
		})
	}
}

func TestFFMpegTransWorker_Transcode(t *testing.T) {
	tests := []struct {
		name      string
		inputPath string
	}{
		{
			name:      "MP4 H264",
			inputPath: "testdata/input_h264.mp4",
		},
		{
			name:      "MKV H265",
			inputPath: "testdata/input_h265.mkv",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := os.Stat(tt.inputPath); os.IsNotExist(err) {
				t.Skipf("Skipping test %s: input file %s not found.", tt.name, tt.inputPath)
			}

			tempDir := t.TempDir()
			testInputCopy := path.Join(tempDir, path.Base(tt.inputPath))

			// Determine expected output name based on logic in getOutputFilePathAndName
			_, outputName := getOutputFilePathAndName(testInputCopy)
			testOutputCopy := path.Join(tempDir, outputName)

			inputData, err := os.ReadFile(tt.inputPath)
			if err != nil {
				t.Fatalf("Failed to read test asset: %v", err)
			}
			if err := os.WriteFile(testInputCopy, inputData, 0o644); err != nil {
				t.Fatalf("Failed to copy test asset to temp dir: %v", err)
			}

			ctx := t.Context()
			options := TransWorkerOptions{
				MaxConcurrency: 1,
				TargetQuality:  TargetQualityMedium,
				MaxResolution:  MaxResolution{Width: 1920, Height: 1080},
				MaxFps:         60,
			}
			worker := NewFFMpegTransWorker(ctx, options)

			task := TranscodingTaskInput{
				Files: []string{testInputCopy},
			}

			if _, err := worker.Dispatch(ctx, task); err != nil {
				t.Fatalf("Failed to dispatch task: %v", err)
			}

			finished, result := worker.WaitTask(ctx)
			if finished {
				t.Fatal("Worker finished unexpectedly without returning result")
			}

			if result.Err != nil {
				t.Fatalf("Transcoding failed: %v", result.Err)
			}

			if _, err := os.Stat(testOutputCopy); os.IsNotExist(err) {
				t.Errorf("Expected output file %s was not created", testOutputCopy)
			}

			// Verify transcoded metadata exists in result
			if info, ok := result.TranscodedFiles[testOutputCopy]; !ok {
				t.Errorf("Result does not contain info for %s", testOutputCopy)
			} else {
				if info.duration <= 0 || info.Width == 0 || info.Height == 0 {
					t.Errorf("Invalid transcoded video: %+v", info)
				}
				// debug output info
				t.Logf("Transcoded file info: Codec=%s, Resolution=%dx%d, Fps=%.2f, Bitrate=%d", info.Codec, info.Width, info.Height, info.Fps, info.Bitrate)
			}
		})
	}
}

func TestProbeReadsMatroskaVideoDuration(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe unavailable")
	}
	info, err := peekVideoInfo(t.Context(), "testdata/input_h265.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if !info.hasAudio || info.videoDuration < 8 || info.videoDuration >= info.duration {
		t.Fatalf("expected video from its duration tag and a longer container, got %+v", info)
	}
}

func TestValidateOutputIdentifiesFailedCheck(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*VideoInfo)
		want   string
	}{
		{"codec", func(info *VideoInfo) { info.Codec = CodecH264 }, "video codec: expected h265, got h264"},
		{"audio", func(info *VideoInfo) { info.hasAudio = false }, "audio present: expected true, got false"},
		{"canvas", func(info *VideoInfo) { info.Width = 638 }, "canvas: expected 640x360, got 638x360"},
		{"video duration", func(info *VideoInfo) { info.videoDuration = 2 }, "video stream duration: expected at least 3.000s, got 2.000s (container 4.000s)"},
		{"container duration", func(info *VideoInfo) { info.videoDuration, info.duration = 0, 2 }, "container duration: expected at least 3.000s, got 2.000s (video stream duration unavailable)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			info := VideoInfo{Codec: CodecH265, Width: 640, Height: 360, hasAudio: true, duration: 4, videoDuration: 4}
			test.change(&info)
			err := validateOutput(info, CodecHEVC, true, MaxResolution{640, 360}, MaxResolution{640, 360}, 3)
			requireDiagnostic(t, err, test.want)
		})
	}
	info := VideoInfo{Codec: CodecH265, Width: 640, Height: 360, duration: 4}
	err := validateOutput(info, CodecHEVC, false, MaxResolution{}, MaxResolution{320, 240}, 3)
	requireDiagnostic(t, err, "width 320, height 240", "got 640x360")
}

package transworker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	ffmpeg "github.com/u2takey/ffmpeg-go"
)

type FFMpegTransWorker struct {
	taskCh   chan ParsedTranscodingTaskInput
	resultCh chan TranscodingResult
	options  TransWorkerOptions
}

func NewFFMpegTransWorker(ctx context.Context, options TransWorkerOptions) *FFMpegTransWorker {
	worker := FFMpegTransWorker{
		taskCh:   make(chan ParsedTranscodingTaskInput, 10240),
		resultCh: make(chan TranscodingResult, 10240),
		options:  options,
	}
	for i := 0; i < options.MaxConcurrency; i++ {
		go worker.run(ctx)
	}
	return &worker
}

func (w *FFMpegTransWorker) run(ctx context.Context) {
	defer func() {
		fmt.Println("worker exiting")
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case task, ok := <-w.taskCh:
			if !ok {
				return
			}
			result := w.transcode(ctx, task)
			w.resultCh <- result
		}
	}
}

// parseTaskInput parses the transcoding task input and returns a structured representation of the input. Return nil if the input does not need transcoding, return an error if the input is invalid or cannot be parsed.
func (w *FFMpegTransWorker) parseTaskInput(ctx context.Context, task TranscodingTaskInput) (*ParsedTranscodingTaskInput, error) {
	result := ParsedTranscodingTaskInput{
		TranscodingTaskInput: task,
		Infos:                make(map[string]VideoInfo),
	}
	for _, file := range task.Files {
		videoInfo, err := peekVideoInfo(ctx, file)
		if err != nil {
			return nil, fmt.Errorf("probe %q: %w", file, err)
		}
		result.Infos[file] = *videoInfo
	}
	if len(result.Infos) == 0 {
		return nil, ErrNoFilesToTranscode
	}

	// check if the files need to be transcoded, if not, return the original files as transcoded files
	needTranscode := len(task.Files) > 1 // if there are more than one file, we need to transcode to concatenate them into one file
	if !needTranscode {
		for _, videoInfo := range result.Infos {
			if !slices.Contains(w.options.SkipCodecs, videoInfo.Codec) {
				needTranscode = true
				break
			}
			if exceedsResolution(videoInfo, w.options.MaxResolution) {
				needTranscode = true
				break
			}
			if w.options.MaxFps > 0 && videoInfo.Fps > float64(w.options.MaxFps) {
				needTranscode = true
				break
			}
		}
	}
	if !needTranscode {
		return nil, nil
	}

	return &result, nil
}

func (w *FFMpegTransWorker) transcode(ctx context.Context, task ParsedTranscodingTaskInput) TranscodingResult {
	// prepare result
	result := TranscodingResult{
		OriginalFiles: task.Infos,
	}

	outputFilePath, outputFileName := getOutputFilePathAndName(task.Files[0])
	tempDir, err := os.MkdirTemp(filepath.Dir(outputFilePath), ".ffmpeg-transcode-*")
	if err != nil {
		result.Err = err
		return result
	}
	defer os.RemoveAll(tempDir)
	tempOutput := filepath.Join(tempDir, outputFileName)

	codec, quality := w.options.TargetCodec, w.options.TargetQuality
	globalQuality := globalQualityFor(codec, quality)
	first := task.Infos[task.Files[0]]
	maxResolution, maxFps := w.options.MaxResolution, float64(w.options.MaxFps)
	hasAudio := first.hasAudio
	var canvas MaxResolution
	if len(task.Files) == 1 {
		fpsLimit := float64(0)
		if maxFps > 0 && first.Fps > maxFps {
			fpsLimit = maxFps
		}
		scaleLimit := MaxResolution{}
		if exceedsResolution(first, maxResolution) || first.Width%2 != 0 || first.Height%2 != 0 {
			scaleLimit = boundedResolution(first, maxResolution)
		}
		err = monoFileFFPipeline(ctx, first.FilePath, tempOutput, globalQuality, maxBitrateForQualityLevel(first, quality), fpsLimit, scaleLimit, codec)
	} else {
		var concatFps float64
		for _, info := range task.Infos {
			size := boundedResolution(info, maxResolution)
			canvas.Width = max(canvas.Width, size.Width)
			canvas.Height = max(canvas.Height, size.Height)
			hasAudio = hasAudio || info.hasAudio
			concatFps = max(concatFps, info.Fps)
		}
		if concatFps <= 0 {
			concatFps = 30
		}
		if maxFps > 0 {
			concatFps = min(concatFps, maxFps)
		}
		canvasInfo := VideoInfo{Width: canvas.Width, Height: canvas.Height}
		err = multiFileFFPipeline(ctx, task, tempOutput, globalQuality, maxBitrateForQualityLevel(canvasInfo, quality), concatFps, canvas, hasAudio, codec)
	}
	if err != nil {
		result.Err = err
		return result
	}

	output, err := peekVideoInfo(ctx, tempOutput)
	if err != nil {
		result.Err = fmt.Errorf("probe output: %w", err)
		return result
	}
	var minDuration float64
	for _, file := range task.Files {
		info := task.Infos[file]
		minDuration += info.videoDuration
		if info.videoDuration <= 0 && !info.hasAudio {
			minDuration += info.duration
		}
	}
	// Filters and muxers can round the final timestamp of each segment.
	minDuration = max(0, minDuration-0.1-float64(len(task.Files))/max(output.Fps, 1))
	if err := validateOutput(*output, codec, hasAudio, canvas, maxResolution, minDuration); err != nil {
		result.Err = err
		return result
	}
	if err := ctx.Err(); err != nil {
		result.Err = err
		return result
	}

	err = publishOutput(tempOutput, outputFilePath, task.Files)
	if err != nil {
		result.Err = fmt.Errorf("publish output %q: %w", outputFilePath, err)
		return result
	}

	output.FilePath = outputFilePath
	result.TranscodedFiles = map[string]VideoInfo{outputFilePath: *output}
	for _, file := range task.Files {
		if file != outputFilePath {
			if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
				result.Err = errors.Join(result.Err, fmt.Errorf("output published, remove source %q: %w", file, err))
			}
		}
	}
	return result
}

func validateOutput(output VideoInfo, codec Codec, hasAudio bool, canvas, limit MaxResolution, minDuration float64) error {
	expectedCodec := CodecAV1
	if codec == CodecHEVC {
		expectedCodec = CodecH265
	}
	switch {
	case output.Codec != expectedCodec:
		return fmt.Errorf("output video codec: expected %s, got %s", expectedCodec, output.Codec)
	case output.hasAudio != hasAudio:
		return fmt.Errorf("output audio present: expected %t, got %t", hasAudio, output.hasAudio)
	case output.duration <= 0:
		return fmt.Errorf("output container duration: expected above 0s, got %.3fs", output.duration)
	case canvas.Width > 0 && (output.Width != canvas.Width || output.Height != canvas.Height):
		return fmt.Errorf("output canvas: expected %dx%d, got %dx%d", canvas.Width, canvas.Height, output.Width, output.Height)
	case exceedsResolution(output, limit):
		return fmt.Errorf("output dimensions: expected within configured limits (width %d, height %d, zero means unlimited), got %dx%d", limit.Width, limit.Height, output.Width, output.Height)
	case output.videoDuration > 0 && output.videoDuration < minDuration:
		return fmt.Errorf("output video stream duration: expected at least %.3fs, got %.3fs (container %.3fs)", minDuration, output.videoDuration, output.duration)
	case output.videoDuration <= 0 && output.duration < minDuration:
		return fmt.Errorf("output container duration: expected at least %.3fs, got %.3fs (video stream duration unavailable)", minDuration, output.duration)
	}
	return nil
}

func publishOutput(tempOutput, output string, inputs []string) error {
	if !slices.Contains(inputs, output) {
		// An extension change can put the output at an unrelated file's path.
		return os.Link(tempOutput, output)
	}
	info, err := os.Stat(output)
	if err != nil {
		return err
	}
	if err := os.Chmod(tempOutput, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Rename(tempOutput, output)
}

func exceedsResolution(info VideoInfo, limit MaxResolution) bool {
	return (limit.Width > 0 && info.Width > limit.Width) || (limit.Height > 0 && info.Height > limit.Height)
}

func boundedResolution(info VideoInfo, limit MaxResolution) MaxResolution {
	width, height := info.Width, info.Height
	if limit.Width > 0 {
		width = min(width, limit.Width)
	}
	if limit.Height > 0 {
		height = min(height, limit.Height)
	}
	return MaxResolution{Width: width &^ 1, Height: height &^ 1}
}

func targetEncoder(codec Codec) string {
	if codec == CodecHEVC {
		return "hevc_vaapi"
	}
	return "av1_vaapi"
}

func hevcTagForOutput(codec Codec, outputFilePath string) string {
	if codec == CodecHEVC && strings.EqualFold(path.Ext(outputFilePath), ".mp4") {
		return "hvc1"
	}
	return ""
}

func globalQualityFor(codec Codec, level TargetQualityLevel) int {
	if codec == CodecHEVC {
		switch level {
		case TargetQualityLow:
			return 36
		case TargetQualityMedium:
			return 28
		case TargetQualityHigh:
			return 20
		}
		return 28
	}

	switch level {
	case TargetQualityLow:
		return 100
	case TargetQualityMedium:
		return 60
	case TargetQualityHigh:
		return 40
	}
	return 60
}

func encoderArgs(outputFilePath string, globalQuality int, maxBitrate uint, targetCodec Codec) ffmpeg.KwArgs {
	outputKwargs := ffmpeg.KwArgs{
		"c:v":            targetEncoder(targetCodec),
		"global_quality": strconv.Itoa(globalQuality),
		"rc_mode":        "QVBR",
		"async_depth":    "4",
		"b:v":            strconv.Itoa(int(maxBitrate)/1000) + "k",
		"maxrate":        strconv.Itoa(int(maxBitrate)/1000) + "k",
		"bufsize":        strconv.Itoa(int(maxBitrate)/500) + "k",
		"level":          "5.2",
	}
	if tag := hevcTagForOutput(targetCodec, outputFilePath); tag != "" {
		outputKwargs["tag:v"] = tag
	}
	return outputKwargs
}

func monoFileFFOutput(ctx context.Context, input *ffmpeg.Stream, outputFilePath string, globalQuality int, maxBitrate uint, needVideoFilter bool, targetCodec Codec) *ffmpeg.Stream {
	outputKwargs := encoderArgs(outputFilePath, globalQuality, maxBitrate, targetCodec)
	outputKwargs["c:a"] = "copy"
	outputKwargs["c:s"] = "copy"
	if needVideoFilter {
		outputKwargs["filter_hw_device"] = "gpu"
		outputKwargs["map"] = []string{"0:a?", "0:s?"}
	} else {
		outputKwargs["map"] = []string{"0:v:0", "0:a?", "0:s?"}
	}
	return ffmpeg.OutputContext(ctx, []*ffmpeg.Stream{input}, outputFilePath, outputKwargs).OverWriteOutput()
}

func monoFileFFInput(inputFilePath string, maxFps float64, maxResolution MaxResolution, targetCodec Codec) (*ffmpeg.Stream, bool) {
	needVideoFilter := targetCodec == CodecHEVC || maxFps > 0 || (maxResolution.Width > 0 && maxResolution.Height > 0)
	if needVideoFilter {
		inputKwargs := ffmpeg.KwArgs{"init_hw_device": "vaapi=gpu:/dev/dri/renderD128"}
		if targetCodec == CodecHEVC {
			inputKwargs["reinit_filter:v:0"] = "0"
		}
		input := ffmpeg.Input(inputFilePath, inputKwargs)
		if maxFps > 0 {
			input = input.Filter("fps", ffmpeg.Args{fmt.Sprintf("fps=%f", maxFps)})
		}
		if maxResolution.Width > 0 && maxResolution.Height > 0 {
			input = input.Filter("scale", ffmpeg.Args{fmt.Sprintf("w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2", maxResolution.Width, maxResolution.Height)})
		}
		return input.Filter("format", ffmpeg.Args{"nv12"}).Filter("hwupload", nil), true
	}
	return ffmpeg.Input(inputFilePath, ffmpeg.KwArgs{"hwaccel": "vaapi", "hwaccel_device": "/dev/dri/renderD128", "hwaccel_output_format": "vaapi"}), false
}

func monoFileFFPipeline(ctx context.Context, inputFilePath string, outputFilePath string, globalQuality int, maxBitrate uint, maxFps float64, maxResolution MaxResolution, targetCodec Codec) error {
	input, needVideoFilter := monoFileFFInput(inputFilePath, maxFps, maxResolution, targetCodec)
	output := monoFileFFOutput(ctx, input, outputFilePath, globalQuality, maxBitrate, needVideoFilter, targetCodec)
	return runFFmpeg(ctx, "single-file encode", output.GetArgs())
}

func multiFileFFPipeline(ctx context.Context, task ParsedTranscodingTaskInput, outputFilePath string, globalQuality int, maxBitrate uint, fps float64, canvas MaxResolution, hasAudio bool, targetCodec Codec) error {
	if canvas.Width < 2 || canvas.Height < 2 {
		return fmt.Errorf("invalid concat canvas: %dx%d", canvas.Width, canvas.Height)
	}
	args := []string{"-init_hw_device", "vaapi=gpu:/dev/dri/renderD128", "-filter_hw_device", "gpu"}
	var filters []string
	var segments strings.Builder
	for i, file := range task.Files {
		args = append(args, "-i", file)
		// Fit the display aspect ratio inside the canvas, with even dimensions for NV12.
		filters = append(filters, fmt.Sprintf(
			"[%d:v:0]fps=fps=%.9f:start_time=0:eof_action=pass,scale=w='max(2,trunc(min(%d,min(ih,%d)*dar)/2)*2)':h='max(2,trunc(min(ih,min(%d,%d/dar))/2)*2)',setsar=1,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,format=yuv420p[v%d]",
			i, fps, canvas.Width, canvas.Height, canvas.Height, canvas.Width, canvas.Width, canvas.Height, i))
		info := task.Infos[file]
		if info.hasAudio {
			filters = append(filters, fmt.Sprintf("[%d:a:0]aresample=48000:async=1:first_pts=0,aformat=channel_layouts=stereo,apad=whole_dur=%.9f[a%d]", i, 1/fps, i))
		} else {
			// Concat pads non-final segments itself. One frame of silence also
			// gives a one-frame video segment a positive concat offset.
			duration := 1 / fps
			if hasAudio && i == len(task.Files)-1 {
				duration = max(duration, info.videoDuration)
				if info.videoDuration <= 0 {
					duration = max(duration, info.duration)
				}
			}
			filters = append(filters, fmt.Sprintf("anullsrc=r=48000:cl=stereo:d=%.9f[a%d]", duration, i))
		}
		fmt.Fprintf(&segments, "[v%d][a%d]", i, i)
	}
	filters = append(filters, fmt.Sprintf("%sconcat=n=%d:v=1:a=1[video][audio]", segments.String(), len(task.Files)),
		"[video]format=nv12,hwupload[out]")
	if !hasAudio {
		filters = append(filters, "[audio]anullsink")
	}
	args = append(args, "-filter_complex", strings.Join(filters, ";"), "-map", "[out]")
	if hasAudio {
		args = append(args, "-map", "[audio]", "-c:a", "aac")
	}
	args = append(args, ffmpeg.ConvertKwargsToCmdLineArgs(encoderArgs(outputFilePath, globalQuality, maxBitrate, targetCodec))...)
	args = append(args, "-y", outputFilePath)
	return runFFmpeg(ctx, "concat encode", args)
}

func getOutputFilePathAndName(inputFilePath string) (string, string) {
	// split the input file path into directory, base name and extension
	dir, file := path.Split(inputFilePath)
	ext := path.Ext(file)
	baseName := file[:len(file)-len(ext)]
	// replace the extension with .mkv or .mp4 depending on the original extension. if the original extension is already .mkv or .mp4, keep it as is, otherwise change it to .mkv
	if strings.EqualFold(ext, ".mkv") || strings.EqualFold(ext, ".mp4") {
		return dir + baseName + ext, baseName + ext
	}
	return dir + baseName + ".mkv", baseName + ".mkv"
}

func maxBitrateForQualityLevel(videoInfo VideoInfo, level TargetQualityLevel) uint {
	// for standard 4k:
	// - low quality: 2 Mbps
	// - medium quality: 5 Mbps
	// - high quality: 10 Mbps
	// for 1080p:
	// - low quality: 1 Mbps
	// - medium quality: 3 Mbps
	// - high quality: 5 Mbps
	// for 720p:
	// - low quality: 0.5 Mbps
	// - medium quality: 1.5 Mbps
	// - high quality: 3 Mbps
	// we use the resolution to determine the bitrate, and we use the target quality level to determine the multiplier for the bitrate

	pixels := float64(videoInfo.Width * videoInfo.Height)
	sqrtPixels := math.Sqrt(pixels)

	var multiplier float64
	switch level {
	case TargetQualityLow:
		multiplier = 700.0
	case TargetQualityMedium:
		multiplier = 1800.0
	case TargetQualityHigh:
		multiplier = 3500.0
	}

	return uint(sqrtPixels * multiplier)
}

// Dispatch dispatches a transcoding task to the worker. Return (needTranscode, error)
func (w *FFMpegTransWorker) Dispatch(ctx context.Context, task TranscodingTaskInput) (bool, error) {
	parsedTask, err := w.parseTaskInput(ctx, task)
	if err != nil {
		return false, err
	}
	if parsedTask == nil {
		return false, nil
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case w.taskCh <- *parsedTask:
		return true, nil
	}
}

// WaitTask waits for the transcoding result of the dispatched task, and returns a boolean indicating if all tasks are finished, the transcoding result if available, and any error that occurred during transcoding. If the context is canceled while waiting, it should return immediately with an appropriate error.
func (w *FFMpegTransWorker) WaitTask(ctx context.Context) (bool, *TranscodingResult) {
	select {
	case <-ctx.Done():
		// close the channels to stop the worker goroutines
		close(w.taskCh)
		close(w.resultCh)
		return true, nil
	case result, ok := <-w.resultCh:
		if !ok {
			return true, nil
		}
		return false, &result
	}
}

// interface guard
var _ TransWorker = (*FFMpegTransWorker)(nil)

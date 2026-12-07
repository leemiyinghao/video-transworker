package transworker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/vansante/go-ffprobe"
)

func peekVideoInfo(ctx context.Context, filePath string, inputOptions ...string) (*VideoInfo, error) {
	var probeData struct {
		Format  *ffprobe.Format
		Streams []struct {
			ffprobe.Stream
			ExtradataSize int `json:"extradata_size"`
			Tags          struct {
				ffprobe.StreamTags
				Duration string `json:"DURATION"`
			} `json:"tags"`
			SideData []struct {
				Rotation *int
			} `json:"side_data_list"`
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	args := []string{"-v", "error", "-of", "json", "-show_format", "-show_streams"}
	args = append(args, inputOptions...)
	cmd := exec.CommandContext(probeCtx, "ffprobe", append(args, "-i", filePath)...)
	data, err := cmd.Output()
	if err != nil {
		if probeCtx.Err() != nil {
			return nil, fmt.Errorf("ffprobe: %w", probeCtx.Err())
		}
		if failure, ok := err.(*exec.ExitError); ok && len(failure.Stderr) > 0 {
			return nil, fmt.Errorf("ffprobe: %w: %s", err, strings.TrimSpace(string(failure.Stderr)))
		}
		return nil, fmt.Errorf("ffprobe: %w", err)
	}
	if err := json.Unmarshal(data, &probeData); err != nil {
		return nil, err
	}
	vi := VideoInfo{
		FilePath: filePath,
	}
	// check file size
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		return nil, err
	}
	vi.FileSize = uint64(fileInfo.Size())
	videoIndex := -1
	for i, stream := range probeData.Streams {
		switch stream.CodecType {
		case string(ffprobe.StreamVideo):
			if videoIndex == -1 {
				videoIndex = i
			}
		case string(ffprobe.StreamAudio):
			vi.hasAudio = true
		}
	}
	if videoIndex == -1 {
		return nil, fmt.Errorf("no video stream found in file: %s", filePath)
	}
	video := probeData.Streams[videoIndex]
	if video.Width <= 0 || video.Height <= 0 {
		return nil, fmt.Errorf("invalid video dimensions in %q: %dx%d", filePath, video.Width, video.Height)
	}
	vi.Codec = parseCodec(video.CodecName)
	vi.codecTag = video.CodecTagString
	vi.extradataSize = video.ExtradataSize
	vi.Width = uint(video.Width)
	vi.Height = uint(video.Height)
	rotation := video.Tags.Rotate
	for _, sideData := range video.SideData {
		if sideData.Rotation != nil {
			rotation = *sideData.Rotation
			break
		}
	}
	vi.rotation = rotation
	if rotation%180 == 90 || rotation%180 == -90 {
		vi.Width, vi.Height = vi.Height, vi.Width
	}
	vi.videoDuration, _ = strconv.ParseFloat(video.Duration, 64)
	if vi.videoDuration <= 0 {
		// Matroska often exposes the stream end timestamp only as a tag.
		var hours, minutes int
		var seconds float64
		if _, err := fmt.Sscanf(video.Tags.Duration, "%d:%d:%f", &hours, &minutes, &seconds); err == nil {
			start, _ := strconv.ParseFloat(video.StartTime, 64)
			vi.videoDuration = max(0, float64(hours*3600+minutes*60)+seconds-start)
		}
	}
	if probeData.Format != nil {
		vi.duration = probeData.Format.DurationSeconds
	}
	vi.Fps = parseFrameRate(video.AvgFrameRate)
	if vi.Fps == 0 {
		vi.Fps = parseFrameRate(video.RFrameRate)
	}
	if bitrate, err := strconv.ParseUint(video.BitRate, 10, 64); err == nil {
		vi.Bitrate = bitrate
	} else if vi.duration > 0 {
		vi.Bitrate = uint64(float64(vi.FileSize*8) / vi.duration)
	}
	return &vi, nil
}

func parseFrameRate(rate string) float64 {
	numerator, denominator, fraction := strings.Cut(rate, "/")
	fps, _ := strconv.ParseFloat(numerator, 64)
	if fraction {
		divisor, _ := strconv.ParseFloat(denominator, 64)
		if divisor <= 0 {
			return 0
		}
		fps /= divisor
	}
	return fps
}

func parseCodec(codecName string) Codec {
	switch codecName {
	case "av1":
		return CodecAV1
	case "h264":
		return CodecH264
	case "h265", "hevc":
		return CodecH265
	case "vp9":
		return CodecVP9
	default:
		return CodecUnknown
	}
}

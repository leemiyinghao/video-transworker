package transworker

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const ffmpegStallTimeout = 10 * time.Minute

func runFFmpeg(ctx context.Context, stage string, args []string) error {
	args = append([]string{"-v", "error", "-xerror", "-progress", "pipe:1", "-stats_period", "5"}, args...)
	return runFFmpegCommand(ctx, stage, ffmpegStallTimeout, "ffmpeg", args...)
}

func runFFmpegCommand(ctx context.Context, stage string, stallTimeout time.Duration, name string, args ...string) error {
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := exec.CommandContext(runCtx, name, args...)
	cmd.WaitDelay = 5 * time.Second

	progress := &ffmpegProgress{advanced: make(chan struct{}, 1)}
	var stderr bytes.Buffer
	cmd.Stdout = progress
	cmd.Stderr = &stderr
	go func() {
		idle := time.NewTimer(stallTimeout)
		defer idle.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-progress.advanced:
				idle.Reset(stallTimeout)
			case <-idle.C:
				cancel(fmt.Errorf("no FFmpeg progress for %s", stallTimeout))
				return
			}
		}
	}()

	err := cmd.Run()
	diagnostic := strings.TrimSpace(stderr.String())
	if err == nil {
		if diagnostic != "" {
			// Some demuxer errors are printed at error level even with exit zero.
			return fmt.Errorf("%s: ffmpeg reported an error: %s", stage, diagnostic)
		}
		return nil
	}
	if cause := context.Cause(runCtx); cause != nil {
		err = fmt.Errorf("%w (process result: %v)", cause, err)
	}
	if diagnostic != "" {
		return fmt.Errorf("%s: ffmpeg: %w: %s", stage, err, diagnostic)
	}
	return fmt.Errorf("%s: ffmpeg: %w", stage, err)
}

type ffmpegProgress struct {
	advanced chan struct{}
	partial  string
	frame    int64
	timeUS   int64
}

func (p *ffmpegProgress) Write(data []byte) (int, error) {
	p.partial += string(data)
	for {
		line, remaining, complete := strings.Cut(p.partial, "\n")
		if !complete {
			return len(data), nil
		}
		p.partial = remaining
		key, raw, _ := strings.Cut(line, "=")
		value, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		switch {
		case key == "frame" && value > p.frame:
			p.frame = value
		case key == "out_time_us" && value > p.timeUS:
			p.timeUS = value
		default:
			continue
		}
		select {
		case p.advanced <- struct{}{}:
		default:
		}
	}
}

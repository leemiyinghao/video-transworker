package transworker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestFFmpegCommandDiagnostics(t *testing.T) {
	t.Run("reports stderr and exit code", func(t *testing.T) {
		err := runFFmpegCommand(t.Context(), "concat encode", time.Second, "sh", "-c", "echo 'encoder failed' >&2; exit 3")
		requireDiagnostic(t, err, "concat encode", "exit status 3", "encoder failed")
	})

	t.Run("rejects FFmpeg error diagnostics on exit zero", func(t *testing.T) {
		err := runFFmpegCommand(t.Context(), "concat encode", time.Second, "sh", "-c", "echo 'File ended prematurely' >&2")
		requireDiagnostic(t, err, "concat encode", "ffmpeg reported an error", "File ended prematurely")
	})

	t.Run("reports process death without stderr", func(t *testing.T) {
		err := runFFmpegCommand(t.Context(), "single-file encode", time.Second, "sh", "-c", "kill -TERM $$")
		requireDiagnostic(t, err, "single-file encode", "signal: terminated")
	})

	t.Run("reports cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := runFFmpegCommand(ctx, "concat encode", time.Second, "sh", "-c", "exit 0")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
		requireDiagnostic(t, err, "concat encode", "context canceled")
	})

	t.Run("repeated counts do not mask a stall", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		err := runFFmpegCommand(ctx, "concat encode", 150*time.Millisecond, "sh", "-c",
			"echo 'last diagnostic' >&2; while :; do echo frame=1; sleep 0.02; done")
		requireDiagnostic(t, err, "no FFmpeg progress for 150ms", "last diagnostic")
	})

	t.Run("advancing counts extend the deadline", func(t *testing.T) {
		err := runFFmpegCommand(t.Context(), "concat encode", 250*time.Millisecond, "sh", "-c",
			"for frame in 1 2 3 4 5 6; do echo frame=$frame; sleep 0.06; done")
		if err != nil {
			t.Fatal(err)
		}
	})
}

func requireDiagnostic(t *testing.T, err error, fragments ...string) {
	t.Helper()
	for _, fragment := range fragments {
		if err == nil || !strings.Contains(err.Error(), fragment) {
			t.Fatalf("diagnostic %q missing from %v", fragment, err)
		}
	}
}

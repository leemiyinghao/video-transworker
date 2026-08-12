package main

import (
	"bytes"
	"errors"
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

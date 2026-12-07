package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestScanCacheUsesResolvedConfigAndFileStamp(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "transworker.yaml")
	path := filepath.Join(root, "video.mp4")
	calls := filepath.Join(root, "calls")
	write := func(path, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(configPath, "skip_codecs: [h264]\nmax_fps: 60\n", 0o644)
	write(path, "first file", 0o644)
	write(filepath.Join(root, "ffprobe"), `#!/bin/sh
printf x >> "$PROBE_CALLS"
printf '%s\n' '{"streams":[{"codec_name":"h264","codec_type":"video","width":320,"height":240,"avg_frame_rate":"30/1"}]}'
`, 0o755)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PROBE_CALLS", calls)

	run := func(want string) {
		t.Helper()
		conf, err := LoadConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}
		dispatchAndWait(path, conf)
		got, err := os.ReadFile(calls)
		if err != nil || string(got) != want {
			t.Fatalf("probe calls = %q, %v, want %q", got, err, want)
		}
	}
	run("x")
	if _, err := os.Stat(configPath + ".scan-cache.json"); err != nil {
		t.Fatal(err)
	}
	run("x")
	write(path, "changed file", 0o644)
	run("xx")
	t.Setenv("TRANSWORKER_MAX_FPS", "45")
	run("xxx")
	if runtime.GOOS == "linux" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		replacement := filepath.Join(root, "replacement")
		write(replacement, "another file", 0o644)
		if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacement, path); err != nil {
			t.Fatal(err)
		}
		run("xxxx")
	}
}

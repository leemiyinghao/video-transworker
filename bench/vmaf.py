#!/usr/bin/env python3
import argparse
import csv
import json
import os
from pathlib import Path
import shutil
from statistics import median
import subprocess
import sys
from tempfile import TemporaryDirectory
import time

SOURCES = {
    "johnny": "Johnny_1280x720_60.y4m",
    "old-town-cross": "old_town_cross_420_720p50.y4m",
    "park-joy": "park_joy_420_720p50.y4m",
}
SOURCE_ROOT = "https://media.xiph.org/video/derf/y4m/"
TARGETS = {"low": 70, "medium": 80, "high": 90}
CODECS = {"av1": ("av1", "av01"), "hevc": ("hevc", "hvc1")}
FRAME_COUNT = 120


def run(*args):
    result = subprocess.run(args, capture_output=True, text=True)
    if result.returncode or result.stderr.strip():
        raise RuntimeError(f"{args[0]} failed (exit {result.returncode}): {result.stderr.strip()}")
    return result.stdout


def ffmpeg(*args):
    return run("ffmpeg", "-nostdin", "-v", "error", "-xerror", *args)


def reference(name, directory):
    path = directory / f"{name}-720p30-{FRAME_COUNT}.mp4"
    if not path.exists():
        # Keep the same high-quality, CLI-readable input for both builds.
        with TemporaryDirectory(dir=directory) as temp:
            prepared = Path(temp) / "reference.mp4"
            ffmpeg("-rw_timeout", "30000000", "-i", SOURCE_ROOT + SOURCES[name],
                   "-vf", "fps=30,format=yuv420p", "-frames:v", str(FRAME_COUNT), "-an",
                   "-c:v", "libx264", "-threads:v", "4", "-preset", "ultrafast", "-crf", "8", prepared)
            os.replace(prepared, path)
    return path


def transcode(binary, source, output, codec, quality):
    shutil.copyfile(source, output)
    env = {key: value for key, value in os.environ.items() if not key.startswith("TRANSWORKER_")}
    config = output.with_suffix(".yaml")
    config.write_text(f"target_codec: {codec}\ntarget_quality: {quality}\nmax_concurrency: 1\n"
                      "max_fps: 30\nmax_resolution: {width: 1280, height: 720}\nskip_codecs: []\n")
    start = time.perf_counter()
    process = subprocess.run([binary, "-c", config, output], env=env, capture_output=True, text=True)
    elapsed = time.perf_counter() - start
    if process.returncode or "Final report: no files failed." not in process.stderr:
        raise RuntimeError(f"{binary} failed for {source.name}: {process.stderr.strip()}")
    return elapsed


def measure(output, source, codec):
    stream, = json.loads(run(
        "ffprobe", "-v", "error", "-select_streams", "v", "-show_entries",
        "stream=index,codec_name,codec_tag_string,width,height,bit_rate,extradata_size,nb_frames", "-of", "json", output
    ))["streams"]
    video_codec, tag = CODECS[codec]
    actual = stream["index"], stream["codec_name"], stream["codec_tag_string"], stream["width"], stream["height"]
    if actual != (0, video_codec, tag, 1280, 720) or stream.get("extradata_size", 0) <= 0:
        raise RuntimeError(f"Unexpected MP4 video track (index, codec, tag, dimensions): {actual}")
    if int(stream["nb_frames"]) != FRAME_COUNT:
        raise RuntimeError(f'Output has {stream["nb_frames"]} frames, expected {FRAME_COUNT}')
    metrics = json.loads(ffmpeg(
        "-i", output, "-i", source, "-filter_complex",
        "[0:v]settb=AVTB,setpts=PTS-STARTPTS[encoded];[1:v]settb=AVTB,setpts=PTS-STARTPTS[reference];"
        "[encoded][reference]libvmaf=model=version=vmaf_v0.6.1:n_threads=4:"
        "shortest=1:log_fmt=json:log_path=/dev/stdout",
        "-an", "-f", "null", "-"
    ))
    if len(metrics["frames"]) != FRAME_COUNT:
        raise RuntimeError(f"Compared {len(metrics['frames'])} frames, expected {FRAME_COUNT}")
    return metrics["pooled_metrics"]["vmaf"]["mean"], int(stream["bit_rate"]) / 1000


def benchmark(args, work):
    cache = args.cache_dir or work
    cache.mkdir(parents=True, exist_ok=True)
    if args.save_mp4:
        args.save_mp4.mkdir()
    inputs = {name: reference(name, cache) for name in SOURCES}
    builds = [("candidate", args.binary.resolve())]
    if args.baseline:
        builds.insert(0, ("baseline", args.baseline.resolve()))

    report = csv.writer(sys.stdout, lineterminator="\n")
    report.writerow(["build", "source", "codec", "quality", "target", "vmaf", "video_kbps", "seconds"])
    failed = False
    for name, source in inputs.items():
        for codec in CODECS:
            for quality, (tier, target) in enumerate(TARGETS.items()):
                output = work / f"{name}-{codec}-{tier}.mp4"
                timings = {label: [] for label, _ in builds}
                scores = {}
                for repetition in range(args.runs):
                    for label, binary in (builds if repetition % 2 == 0 else reversed(builds)):
                        timings[label].append(transcode(binary, source, output, codec, quality))
                        if repetition == 0:
                            scores[label] = measure(output, source, codec)
                            if label == "candidate" and args.save_mp4:
                                shutil.copyfile(output, args.save_mp4 / output.name)
                for label, _ in builds:
                    vmaf, kbps = scores[label]
                    report.writerow([label, name, codec, tier, target,
                                     f"{vmaf:.3f}", f"{kbps:.1f}", f"{median(timings[label]):.3f}"])
                    sys.stdout.flush()
                    failed |= label == "candidate" and vmaf < target
    return failed


def main():
    parser = argparse.ArgumentParser(description="Measure transworker MP4 quality and bitrate with VMAF.")
    parser.add_argument("binary", type=Path, help="candidate transworker executable")
    parser.add_argument("--baseline", type=Path, help="transworker executable to compare")
    parser.add_argument("--cache-dir", type=Path, help="optional directory for prepared Xiph reference clips")
    parser.add_argument("--save-mp4", type=Path, help="new directory for candidate MP4s to test on Apple platforms")
    parser.add_argument("--runs", type=int, default=3, help="repetitions for median encoding time")
    args = parser.parse_args()
    if args.runs < 1:
        parser.error("--runs must be positive")
    try:
        with TemporaryDirectory(prefix="transworker-vmaf-") as temp:
            return int(benchmark(args, Path(temp)))
    except (OSError, RuntimeError, ValueError, KeyError) as error:
        print(error, file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())

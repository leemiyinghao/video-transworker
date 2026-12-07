package transworker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/Eyevinn/mp4ff/mp4"
)

func writeHEVCRepair(ctx context.Context, source *os.File, output string, movie *mp4.File, packets []hevcPacket, lengthSize int) error {
	moovStart := int64(movie.Moov.StartPos)
	header, err := mp4.DecodeHeader(io.NewSectionReader(source, moovStart, 16))
	if err != nil {
		return err
	}
	moovEnd := moovStart + int64(header.Size)
	delta := int64(movie.Moov.Size()) - int64(header.Size)
	moved := func(offset uint64) uint64 {
		if offset >= uint64(moovEnd) {
			return uint64(int64(offset) + delta)
		}
		return offset
	}
	patches := map[int64]mp4.Box{moovStart: movie.Moov}
	if delta != 0 {
		if err := updateMediaOffsets(movie, patches, moved); err != nil {
			return err
		}
	}
	file, err := os.Create(output)
	if err != nil {
		return err
	}
	defer file.Close()
	var positions []int64
	for offset := range patches {
		positions = append(positions, offset)
	}
	slices.Sort(positions)
	var cursor int64
	for _, offset := range positions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := io.CopyN(file, io.NewSectionReader(source, cursor, offset-cursor), offset-cursor); err != nil {
			return err
		}
		box := patches[offset]
		header, err := mp4.DecodeHeader(io.NewSectionReader(source, offset, 16))
		if err != nil {
			return err
		}
		if err := box.Encode(file); err != nil {
			return err
		}
		cursor = offset + int64(header.Size)
	}
	if _, err := io.Copy(file, io.NewSectionReader(source, cursor, 1<<63-1-cursor)); err != nil {
		return err
	}

	for _, packet := range packets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := replaceSampleParameterSets(file, int64(moved(uint64(packet.Position))), packet.Size, lengthSize); err != nil {
			return fmt.Errorf("update HEVC sample at %d: %w", packet.Position, err)
		}
	}
	if err := file.Close(); err != nil {
		return err
	}
	return checkRepairPackets(ctx, source.Name(), output, moved)
}

func updateMediaOffsets(movie *mp4.File, patches map[int64]mp4.Box, moved func(uint64) uint64) error {
	for _, track := range movie.Moov.Traks {
		if track.Mdia == nil || track.Mdia.Minf == nil || track.Mdia.Minf.Stbl == nil {
			continue
		}
		table := track.Mdia.Minf.Stbl
		if table.Saio != nil {
			return fmt.Errorf("cannot relocate auxiliary sample offsets during HEVC repair")
		}
		if table.Stco != nil {
			for i, offset := range table.Stco.ChunkOffset {
				position := moved(uint64(offset))
				if position >= 1<<32 {
					return fmt.Errorf("HEVC repair exceeds the 32-bit chunk offset table")
				}
				table.Stco.ChunkOffset[i] = uint32(position)
			}
		}
		if table.Co64 != nil {
			for i, offset := range table.Co64.ChunkOffset {
				table.Co64.ChunkOffset[i] = moved(offset)
			}
		}
	}
	for _, box := range movie.Children {
		switch box := box.(type) {
		case *mp4.MoofBox:
			for _, track := range box.Trafs {
				base := box.StartPos
				if track.Tfhd.HasBaseDataOffset() {
					base = track.Tfhd.BaseDataOffset
					if newBase := moved(base); newBase != base {
						track.Tfhd.BaseDataOffset = newBase
						patches[int64(box.StartPos)] = box
					}
				} else if track != box.Trafs[0] && !track.Tfhd.DefaultBaseIfMoof() {
					// The implicit base follows the preceding track's data.
					continue
				}
				for _, run := range track.Truns {
					if !run.HasDataOffset() {
						continue
					}
					start := int64(base) + int64(run.DataOffset)
					if start < 0 {
						return fmt.Errorf("invalid negative fragment data position")
					}
					offset := int64(moved(uint64(start))) - int64(moved(base))
					if offset < -1<<31 || offset >= 1<<31 {
						return fmt.Errorf("HEVC repair exceeds the signed 32-bit fragment data offset")
					}
					if int32(offset) != run.DataOffset {
						run.DataOffset = int32(offset)
						patches[int64(box.StartPos)] = box
					}
				}
			}
		case *mp4.MfraBox:
			for _, index := range box.Tfras {
				for i := range index.Entries {
					entry := &index.Entries[i]
					entry.MoofOffset = moved(entry.MoofOffset)
					if index.Version == 0 && entry.MoofOffset >= 1<<32 {
						return fmt.Errorf("HEVC repair exceeds the 32-bit fragment offset table")
					}
				}
			}
			patches[int64(box.StartPos)] = box
		case *mp4.SidxBox:
			end := box.AnchorPoint - box.FirstOffset
			firstOffset := moved(box.AnchorPoint) - moved(end)
			if firstOffset != box.FirstOffset {
				if box.Version == 0 && firstOffset >= 1<<32 {
					return fmt.Errorf("HEVC repair exceeds the 32-bit segment offset table")
				}
				patches[int64(end-box.Size())] = box
				box.FirstOffset = firstOffset
			}
		}
	}
	return nil
}

func checkRepairPackets(ctx context.Context, source, output string, moved func(uint64) uint64) error {
	digest := func(path string, relocate func(uint64) uint64) ([]byte, error) {
		probeCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		cmd := exec.CommandContext(probeCtx, "ffprobe", "-v", "error", "-show_entries",
			"stream=index,time_base,start_pts,duration_ts:stream_side_data=displaymatrix:packet=stream_index,pts,dts,duration,pos,size",
			"-of", "compact", path)
		hash := sha256.New()
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		pipe, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		lines := bufio.NewScanner(pipe)
		for lines.Scan() {
			line := lines.Text()
			if relocate != nil && strings.HasPrefix(line, "packet|") {
				prefix, rest, found := strings.Cut(line, "|pos=")
				if found {
					position, tail, separator := strings.Cut(rest, "|")
					if offset, err := strconv.ParseUint(position, 10, 64); err == nil {
						line = prefix + "|pos=" + strconv.FormatUint(relocate(offset), 10)
						if separator {
							line += "|" + tail
						}
					}
				}
			}
			fmt.Fprintln(hash, line)
		}
		if err := lines.Err(); err != nil {
			cancel()
			_ = cmd.Wait()
			return nil, err
		}
		if err := cmd.Wait(); err != nil {
			return nil, fmt.Errorf("probe HEVC repair packets: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
		if stderr.Len() != 0 {
			return nil, fmt.Errorf("probe HEVC repair packets: %s", strings.TrimSpace(stderr.String()))
		}
		return hash.Sum(nil), nil
	}
	before, err := digest(source, moved)
	if err != nil {
		return err
	}
	after, err := digest(output, nil)
	if err != nil {
		return err
	}
	if !bytes.Equal(before, after) {
		return fmt.Errorf("HEVC repair changed packet layout, timing, or display metadata")
	}
	return nil
}

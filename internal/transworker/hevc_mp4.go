package transworker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"
)

var errHEVCNeedsEncode = errors.New("packet-copy HEVC repair requires a static decoder configuration")

type hevcRepair struct {
	headers map[hevcSetID][]byte
	copyErr error
}

type hevcSetID struct {
	kind  hevc.NaluType
	layer byte
	id    uint
}

func init() {
	// mp4ff's hvcC reader requires four-byte lengths, although its writer
	// supports all three legal sizes. The size flag is independent of the arrays.
	decode := func(box mp4.Box, err error) (mp4.Box, error) {
		if err != nil {
			return nil, err
		}
		data := box.(*mp4.UnknownBox).Payload()
		if len(data) < 23 {
			return nil, io.ErrUnexpectedEOF
		}
		lengthSize := data[21] & 3
		if lengthSize == 2 {
			return nil, fmt.Errorf("invalid three-byte HEVC NAL length size")
		}
		if lengthSize != 3 {
			data = bytes.Clone(data)
			data[21] |= 3
		}
		config, err := hevc.DecodeHEVCDecConfRec(data)
		config.LengthSizeMinusOne = lengthSize
		return &mp4.HvcCBox{DecConfRec: config}, err
	}
	mp4.SetBoxDecoder("hvcC",
		func(header mp4.BoxHeader, start uint64, reader io.Reader) (mp4.Box, error) {
			return decode(mp4.DecodeUnknown(header, start, reader))
		},
		func(header mp4.BoxHeader, start uint64, reader bits.SliceReader) (mp4.Box, error) {
			return decode(mp4.DecodeUnknownSR(header, start, reader))
		})
}

func isMP4(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".mp4")
}

func runEncode(ctx context.Context, stage string, args []string, codec Codec) error {
	output := args[len(args)-1]
	if codec != CodecHEVC || !isMP4(output) {
		return runFFmpeg(ctx, stage, args)
	}

	// The tee muxer lets MP4 build hvcC from the actual VAAPI packets.
	// Direct MP4 encoding requests global headers, which can disagree with the driver.
	intermediate := filepath.Join(filepath.Dir(output), ".hevc-stage")
	destination := "[f=mp4]file:'" + strings.ReplaceAll(intermediate, "'", "'\\''") + "'"
	args = append(args[:len(args)-1], "-fps_mode", "vfr", "-enc_time_base:v", "filter", "-tag:v", "hev1", "-f", "tee", destination)
	if err := runFFmpeg(ctx, stage, args); err != nil {
		return err
	}

	// Preserve the sample entry size when a driver rounds up without adding a crop.
	video, err := peekVideoInfo(ctx, intermediate, "-nofind_stream_info")
	if err != nil {
		return fmt.Errorf("probe HEVC sample entry: %w", err)
	}
	return remuxHEVC(ctx, []string{"-nofind_stream_info", "-i", intermediate, "-map", "0"}, hevcCropFilter(*video), output)
}

func planHEVCRepair(ctx context.Context, video VideoInfo) (*hevcRepair, error) {
	if video.codecTag == "dvh1" || video.codecTag == "dvhe" {
		return nil, nil
	}
	headerFile, err := os.CreateTemp("", "transworker-hevc-headers-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(headerFile.Name())
	defer headerFile.Close()
	if err := runFFmpeg(ctx, "scan HEVC samples", []string{
		"-ignore_editlist", "1", "-i", video.FilePath, "-map", "0:v:0", "-c:v", "copy",
		"-bsf:v", "filter_units=pass_types=32-34", "-f", "data", "-y", headerFile.Name(),
	}); err != nil {
		return nil, err
	}

	headers := make(map[hevcSetID][]byte)
	seen := make(map[string]bool)
	sequences := bufio.NewScanner(headerFile)
	sequences.Buffer(nil, 1<<17)
	sequences.Split(splitHEVCSet)
	for sequences.Scan() {
		nalu := sequences.Bytes()
		if seen[string(nalu)] {
			continue
		}
		id, err := hevcParameterSetID(nalu)
		if err != nil {
			return nil, err
		}
		if _, exists := headers[id]; exists {
			return &hevcRepair{copyErr: fmt.Errorf("%w: %s ID %d changes midstream", errHEVCNeedsEncode, id.kind, id.id)}, nil
		}
		headers[id] = bytes.Clone(nalu)
		seen[string(nalu)] = true
	}
	if err := sequences.Err(); err != nil {
		return nil, err
	}
	switch {
	case len(headers) != 0:
		return &hevcRepair{headers: headers}, nil
	case video.extradataSize == 0:
		return &hevcRepair{copyErr: fmt.Errorf("%w: missing parameter sets", errHEVCNeedsEncode)}, nil
	case video.codecTag != "hvc1":
		return &hevcRepair{}, nil
	}
	source, err := os.Open(video.FilePath)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	movie, err := mp4.DecodeFile(source, mp4.WithDecodeMode(mp4.DecModeLazyMdat))
	if err != nil {
		return nil, err
	}
	entry, err := hevcSampleEntry(movie)
	if err != nil {
		return nil, err
	}
	padded, err := hasUncroppedPadding(entry)
	if err != nil {
		return nil, err
	}
	if padded {
		return &hevcRepair{}, nil
	}
	return nil, nil
}

func splitHEVCSet(data []byte, atEOF bool) (int, []byte, error) {
	// FFmpeg's coded bitstream filter writes a four-byte Annex B prefix on VPS, SPS, and PPS.
	prefix := []byte{0, 0, 0, 1}
	if len(data) >= len(prefix) {
		if !bytes.HasPrefix(data, prefix) {
			return 0, nil, fmt.Errorf("invalid HEVC parameter set framing")
		}
		if next := bytes.Index(data[len(prefix):], prefix); next >= 0 {
			end := len(prefix) + next
			return end, data[len(prefix):end], nil
		}
		if atEOF {
			return len(data), data[len(prefix):], nil
		}
	}
	if atEOF && len(data) != 0 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return 0, nil, nil
}

func hevcParameterSetID(nalu []byte) (hevcSetID, error) {
	if len(nalu) < 3 {
		return hevcSetID{}, io.ErrUnexpectedEOF
	}
	id := hevcSetID{kind: hevc.GetNaluType(nalu[0]), layer: (nalu[0]&1)<<5 | nalu[1]>>3}
	switch id.kind {
	case hevc.NALU_VPS:
		id.id = uint(nalu[2] >> 4)
	case hevc.NALU_SPS:
		sps, err := hevc.ParseSPSNALUnit(nalu)
		if err != nil {
			return hevcSetID{}, err
		}
		id.id = uint(sps.SpsID)
	case hevc.NALU_PPS:
		reader := bits.NewEBSPReaderFromSlice(nalu[2:])
		id.id = reader.ReadExpGolomb()
		return id, reader.AccError()
	default:
		return hevcSetID{}, fmt.Errorf("unexpected HEVC parameter set type %d", id.kind)
	}
	return id, nil
}

func repairHEVCMP4(ctx context.Context, info VideoInfo, output string, repair hevcRepair) error {
	if repair.copyErr != nil {
		return repair.copyErr
	}
	source, err := os.Open(info.FilePath)
	if err != nil {
		return err
	}
	defer source.Close()
	movie, err := mp4.DecodeFile(source, mp4.WithDecodeMode(mp4.DecModeLazyMdat))
	if err != nil {
		return err
	}
	entry, err := hevcSampleEntry(movie)
	if err != nil {
		return err
	}
	packets, err := hevcPackets(ctx, info.FilePath, movie)
	if err != nil {
		return err
	}
	first := make([]byte, packets[0].Size)
	if _, err := source.ReadAt(first, packets[0].Position); err != nil {
		return err
	}
	lengthSize := int(entry.HvcC.LengthSizeMinusOne) + 1
	openingSample, err := annexBHEVCSample(first, lengthSize)
	if err != nil {
		return err
	}
	if err := mergeHEVCConfig(entry.HvcC, repair.headers, openingSample); err != nil {
		return fmt.Errorf("rebuild HEVC configuration: %w", err)
	}
	if err := cropHEVCConfig(ctx, entry, openingSample, filepath.Dir(output)); err != nil {
		return err
	}
	entry.SetType("hvc1")
	return writeHEVCRepair(ctx, source, output, movie, packets, lengthSize)
}

func hevcSampleEntry(movie *mp4.File) (*mp4.VisualSampleEntryBox, error) {
	if movie.Moov == nil {
		return nil, fmt.Errorf("missing moov box")
	}
	for _, track := range movie.Moov.Traks {
		if track.Mdia == nil || track.Mdia.Hdlr == nil || track.Mdia.Hdlr.HandlerType != "vide" {
			continue
		}
		if track.Mdia.Minf == nil || track.Mdia.Minf.Stbl == nil || track.Mdia.Minf.Stbl.Stsd == nil {
			break
		}
		description := track.Mdia.Minf.Stbl.Stsd
		entry := description.HvcX
		if description.SampleCount == 1 && entry != nil && entry.HvcC != nil {
			return entry, nil
		}
		break
	}
	return nil, fmt.Errorf("unsupported HEVC sample description")
}

func mergeHEVCConfig(config *mp4.HvcCBox, headers map[hevcSetID][]byte, first []byte) error {
	sets := make(map[hevcSetID][]byte)
	for _, kind := range []hevc.NaluType{hevc.NALU_VPS, hevc.NALU_SPS, hevc.NALU_PPS} {
		for _, nalu := range config.GetNalusForType(kind) {
			id, err := hevcParameterSetID(nalu)
			if err != nil {
				return err
			}
			sets[id] = nalu
		}
	}
	var replaced [][]byte
	for id, nalu := range headers {
		if prior := sets[id]; !bytes.Equal(prior, nalu) {
			if prior != nil {
				replaced = append(replaced, nalu)
			}
			sets[id] = nalu
		}
	}
	if len(replaced) != 0 {
		// Replacing a conflicting ID is safe only if the opening sample already
		// overrides that ID before its first slice.
		vps, sps, pps := hevc.GetParameterSetsFromByteStream(first)
		opening := slices.Concat(vps, sps, pps)
		for _, nalu := range replaced {
			if !slices.ContainsFunc(opening, func(first []byte) bool { return bytes.Equal(first, nalu) }) {
				return fmt.Errorf("%w: parameter sets change after the opening sample", errHEVCNeedsEncode)
			}
		}
	}
	ordered := slices.SortedFunc(maps.Keys(sets), func(a, b hevcSetID) int {
		if a.layer != b.layer {
			return int(a.layer) - int(b.layer)
		}
		return int(a.id) - int(b.id)
	})
	byType := make(map[hevc.NaluType][][]byte)
	for _, id := range ordered {
		byType[id.kind] = append(byType[id.kind], sets[id])
	}
	updated, err := mp4.CreateHvcC(byType[hevc.NALU_VPS], byType[hevc.NALU_SPS], byType[hevc.NALU_PPS], true, true, true, true)
	if err != nil {
		return err
	}
	for _, array := range config.NaluArrays {
		if byType[array.NaluType()] == nil {
			updated.NaluArrays = append(updated.NaluArrays, array)
		}
	}
	updated.LengthSizeMinusOne = config.LengthSizeMinusOne
	*config = *updated
	return nil
}

func hevcCropFilter(video VideoInfo) string {
	if video.rotation%180 != 0 && video.rotation%90 == 0 {
		video.Width, video.Height = video.Height, video.Width
	}
	return fmt.Sprintf("hevc_metadata=width=%d:height=%d,filter_units=remove_types=32-34", video.Width, video.Height)
}

func remuxHEVC(ctx context.Context, inputs []string, filter, output string) error {
	args := append([]string{"-copyts"}, inputs...)
	args = append(args, "-c", "copy", "-bsf:v:0", filter, "-tag:v:0", "hvc1", "-y", output)
	return runFFmpeg(ctx, "HEVC MP4 remux", args)
}

func hasUncroppedPadding(entry *mp4.VisualSampleEntryBox) (bool, error) {
	var padded bool
	for _, nalu := range entry.HvcC.GetNalusForType(hevc.NALU_SPS) {
		sps, err := hevc.ParseSPSNALUnit(nalu)
		if err != nil {
			return false, err
		}
		w, h := sps.ImageSize()
		padded = padded || !sps.ConformanceWindowFlag && w >= uint32(entry.Width) && h >= uint32(entry.Height) &&
			(w != uint32(entry.Width) || h != uint32(entry.Height))
	}
	return padded, nil
}

func cropHEVCConfig(ctx context.Context, entry *mp4.VisualSampleEntryBox, first []byte, dir string) error {
	padded, err := hasUncroppedPadding(entry)
	if err != nil || !padded {
		return err
	}

	// FFmpeg rewrites the SPS in a one-sample scratch file. The finished
	// repair uses only its decoder configuration and retains the source timing.
	var raw []byte
	for _, array := range entry.HvcC.NaluArrays {
		for _, nalu := range array.Nalus {
			raw = append(raw, 0, 0, 0, 1)
			raw = append(raw, nalu...)
		}
	}
	raw = append(raw, first...)
	input, output := filepath.Join(dir, "crop.hevc"), filepath.Join(dir, "crop.mp4")
	if err := os.WriteFile(input, raw, 0o600); err != nil {
		return err
	}
	crop := hevcCropFilter(VideoInfo{Width: uint(entry.Width), Height: uint(entry.Height)})
	if err := remuxHEVC(ctx, []string{"-f", "hevc", "-i", input, "-frames:v", "1"}, crop, output); err != nil {
		return err
	}
	configFile, err := os.Open(output)
	if err != nil {
		return err
	}
	defer configFile.Close()
	movie, err := mp4.DecodeFile(configFile, mp4.WithDecodeMode(mp4.DecModeLazyMdat))
	if err != nil {
		return err
	}
	cropped, err := hevcSampleEntry(movie)
	if err != nil {
		return err
	}
	cropped.HvcC.LengthSizeMinusOne = entry.HvcC.LengthSizeMinusOne
	*entry.HvcC = *cropped.HvcC
	return nil
}

type hevcPacket struct {
	Position int64 `json:"pos,string"`
	Size     int64 `json:"size,string"`
}

func hevcPackets(ctx context.Context, path string, movie *mp4.File) ([]hevcPacket, error) {
	var result struct{ Packets []hevcPacket }
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-ignore_editlist", "1", "-select_streams", "v:0",
		"-show_entries", "packet=pos,size", "-of", "json", path)
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("probe HEVC sample positions: %w", err)
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("read HEVC sample positions: %w", err)
	}
	if len(result.Packets) == 0 {
		return nil, fmt.Errorf("missing HEVC samples")
	}
	type extent struct{ start, end uint64 }
	var media []extent
	for _, box := range movie.Children {
		if data, ok := box.(*mp4.MdatBox); ok {
			start := data.PayloadAbsoluteOffset()
			media = append(media, extent{start, start + data.GetLazyDataSize()})
		}
	}
	for _, packet := range result.Packets {
		start := uint64(packet.Position)
		index, found := slices.BinarySearchFunc(media, start, func(data extent, offset uint64) int {
			if data.end <= offset {
				return -1
			}
			if data.start > offset {
				return 1
			}
			return 0
		})
		if !found || packet.Size < 3 || uint64(packet.Size) > media[index].end-start {
			return nil, fmt.Errorf("HEVC sample at %d with size %d lies outside media data", packet.Position, packet.Size)
		}
	}
	return result.Packets, nil
}

func hevcNALSize(prefix []byte) int64 {
	var size [4]byte
	copy(size[4-len(prefix):], prefix)
	return int64(binary.BigEndian.Uint32(size[:]))
}

func annexBHEVCSample(sample []byte, lengthSize int) ([]byte, error) {
	var stream []byte
	for len(sample) > 0 {
		if len(sample) < lengthSize {
			return nil, io.ErrUnexpectedEOF
		}
		length := hevcNALSize(sample[:lengthSize])
		sample = sample[lengthSize:]
		if length < 2 || length > int64(len(sample)) {
			return nil, fmt.Errorf("invalid HEVC NAL unit size %d in opening sample", length)
		}
		stream = append(stream, 0, 0, 0, 1)
		stream = append(stream, sample[:length]...)
		sample = sample[length:]
	}
	return stream, nil
}

func replaceSampleParameterSets(file *os.File, offset, size int64, lengthSize int) error {
	prefix := int64(lengthSize)
	for size > 0 {
		var header [6]byte
		if size < prefix+2 {
			return io.ErrUnexpectedEOF
		}
		if _, err := file.ReadAt(header[:lengthSize+2], offset); err != nil {
			return err
		}
		length := hevcNALSize(header[:lengthSize])
		if length < 2 || length > size-prefix {
			return fmt.Errorf("invalid HEVC NAL unit size %d in sample", length)
		}
		switch hevc.GetNaluType(header[lengthSize]) {
		case hevc.NALU_VPS, hevc.NALU_SPS, hevc.NALU_PPS:
			if length < 3 || length > 65535 {
				return fmt.Errorf("invalid HEVC parameter set size %d", length)
			}
			// Filler keeps all sample sizes and offsets intact while removing
			// parameter sets from hvc1 samples.
			filler := bytes.Repeat([]byte{0xff}, int(length))
			filler[0] = header[lengthSize]&0x81 | 38<<1
			filler[1] = header[lengthSize+1]
			filler[len(filler)-1] = 0x80
			if _, err := file.WriteAt(filler, offset+prefix); err != nil {
				return err
			}
		}
		offset += prefix + length
		size -= prefix + length
	}
	return nil
}

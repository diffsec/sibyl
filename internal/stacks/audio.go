package stacks

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// The clip formats that a speech model reads as a reference.
const (
	FormatWAV = "wav"
	FormatMP3 = "mp3"
)

// MaxClipSeconds is the longest reference clip. VoxCPM2 reads only the
// first 30 seconds, and Fish Audio S2 Pro the same.
const MaxClipSeconds = 60

// MaxClipBytes bounds the size of a clip upload.
const MaxClipBytes = 16 << 20

// ClipInfo returns the format and the length in seconds of a WAV or MP3
// file.
func ClipInfo(b []byte) (string, float64, error) {
	switch {
	case len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WAVE":
		secs, err := wavSeconds(b)
		return FormatWAV, secs, err
	case len(b) >= 3 && (string(b[0:3]) == "ID3" || (b[0] == 0xff && b[1]&0xe0 == 0xe0)):
		secs, err := mp3Seconds(b)
		return FormatMP3, secs, err
	}
	return "", 0, errors.New("the clip is not a WAV or an MP3 file")
}

func wavSeconds(b []byte) (float64, error) {
	var byteRate uint32
	for off := 12; off+8 <= len(b); {
		id := string(b[off : off+4])
		size := int(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		data := off + 8
		switch id {
		case "fmt ":
			if size < 16 || data+16 > len(b) {
				return 0, errors.New("the WAV file has a short fmt chunk")
			}
			byteRate = binary.LittleEndian.Uint32(b[data+8 : data+12])
		case "data":
			if byteRate == 0 {
				return 0, errors.New("the WAV file has no fmt chunk before its data")
			}
			// A stream that was cut short or written live can claim more
			// data than the file holds.
			size = min(size, len(b)-data)
			return float64(size) / float64(byteRate), nil
		}
		off = data + size + size%2
	}
	return 0, errors.New("the WAV file has no data chunk")
}

var (
	mp3Rates1 = [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	mp3Rates2 = [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
	mp3Hz     = map[int][3]int{3: {44100, 48000, 32000}, 2: {22050, 24000, 16000}, 0: {11025, 12000, 8000}}
)

// mp3Seconds walks the MPEG audio frames of a Layer III file and adds up
// their samples. A variable bit rate file has no fixed frame size, so
// only the walk gives its length.
func mp3Seconds(b []byte) (float64, error) {
	off := 0
	if len(b) >= 10 && string(b[0:3]) == "ID3" {
		size := int(b[6]&0x7f)<<21 | int(b[7]&0x7f)<<14 | int(b[8]&0x7f)<<7 | int(b[9]&0x7f)
		off = 10 + size
		if b[5]&0x10 != 0 {
			off += 10 // footer
		}
	}
	var secs float64
	frames := 0
	for off+4 <= len(b) {
		h := binary.BigEndian.Uint32(b[off : off+4])
		if h>>21 != 0x7ff {
			if bytes.HasPrefix(b[off:], []byte("TAG")) {
				break // ID3v1 trailer
			}
			if frames == 0 {
				return 0, errors.New("the MP3 file has no audio frame where one must start")
			}
			break
		}
		version := int(h>>19) & 3
		layer := int(h>>17) & 3
		rateIdx := int(h>>12) & 0xf
		hzIdx := int(h>>10) & 3
		pad := int(h>>9) & 1
		if version == 1 || layer != 1 || hzIdx == 3 || rateIdx == 0 || rateIdx == 15 {
			if frames == 0 {
				return 0, errors.New("only MPEG Layer III (MP3) files with a fixed bit rate index are accepted")
			}
			break
		}
		hz := mp3Hz[version][hzIdx]
		kbps, samples := mp3Rates1[rateIdx], 1152
		if version != 3 {
			kbps, samples = mp3Rates2[rateIdx], 576
		}
		length := samples/8*kbps*1000/hz + pad
		if length < 4 {
			return 0, fmt.Errorf("the MP3 file has a bad frame at byte %d", off)
		}
		secs += float64(samples) / float64(hz)
		frames++
		off += length
	}
	if frames == 0 {
		return 0, errors.New("the MP3 file has no audio frames")
	}
	return secs, nil
}

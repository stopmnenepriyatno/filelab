package httpapi

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"filelab/internal/audio"
)

// maxSniffBytes bounds the header walk: fmt sits at offset 12 in every
// ordinary WAV, and files that prepend LIST/INFO metadata stay far below
// this cap. A file hiding its fmt chunk behind 64 KiB of chunks is
// rejected here although it might decode fine — a deliberate trade:
// rejecting a pathological minority at upload time is cheaper than
// re-reading whole uploads, and the worker stays the validation authority.
const maxSniffBytes = 1 << 16

// sniffWAVHeader reads just the chunk table of an uploaded file and
// returns the sample rate of a mono PCM16 WAV. It performs no decoding:
// it answers "is this plausibly a WAV we can mix" cheaply, while the
// worker's audio.ReadWAV remains the authority that validates chunk
// exactness, data size and sample content.
func sniffWAVHeader(filePath string) (sampleRate uint32, err error) {
	file, err := os.Open(filePath)
	if err != nil {
		return 0, fmt.Errorf("open uploaded file: %w", err)
	}
	defer file.Close()

	buf := make([]byte, maxSniffBytes)
	n, readErr := io.ReadFull(file, buf)
	if readErr != nil &&
		!errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		return 0, fmt.Errorf("read header: %w", readErr)
	}
	buf = buf[:n]

	if len(buf) < 12 || string(buf[0:4]) != "RIFF" || string(buf[8:12]) != "WAVE" {
		return 0, errors.New("not a RIFF/WAVE file")
	}

	// The walk stops at the smaller of the declared RIFF end and the bytes
	// actually read; a truncated file runs out of chunks and lands in the
	// "no fmt chunk" error below.
	riffSize := uint64(binary.LittleEndian.Uint32(buf[4:8]))
	end := riffSize + 8 // uint64: no overflow, a bogus 0xFFFFFFFF just widens end
	limit := uint64(len(buf))

	pos := uint64(12)
	for pos+8 <= end && pos+8 <= limit {
		id := string(buf[pos : pos+4])
		size := uint64(binary.LittleEndian.Uint32(buf[pos+4 : pos+8]))
		body := pos + 8

		if id == "fmt " {
			if size < 16 {
				return 0, errors.New("fmt chunk is too small")
			}
			if body+16 > limit {
				return 0, errors.New("fmt chunk is cut off in the sniff window")
			}
			return validateFmt(buf[body : body+16])
		}
		if id == "data" {
			// data may legally follow LIST/fact chunks but never fmt in the
			// files this service accepts; a data-first table is garbage for
			// our purposes and saying so early helps the user.
			return 0, errors.New("data chunk found before fmt chunk")
		}

		pos = body + size
		if size%2 != 0 {
			pos++ // word-alignment pad byte
		}
	}
	return 0, errors.New("no fmt chunk near the file start")
}

// validateFmt reads the fixed prefix of a fmt chunk body and refuses
// everything this service cannot mix, mirroring audio.ReadWAV's checks.
func validateFmt(chunk []byte) (uint32, error) {
	format := binary.LittleEndian.Uint16(chunk[0:2])
	channels := binary.LittleEndian.Uint16(chunk[2:4])
	sampleRate := binary.LittleEndian.Uint32(chunk[4:8])
	bits := binary.LittleEndian.Uint16(chunk[14:16])

	switch {
	case format != 1:
		return 0, fmt.Errorf("only PCM WAV is supported, got format code %d", format)
	case channels != 1:
		return 0, fmt.Errorf("only mono WAV is supported, got %d channels", channels)
	case bits != 16:
		return 0, fmt.Errorf("only 16-bit WAV is supported, got %d bits", bits)
	case sampleRate == 0 || sampleRate > audio.MaxSampleRate:
		return 0, fmt.Errorf("sample rate %d Hz is outside 1..%d Hz",
			sampleRate, audio.MaxSampleRate)
	}
	return sampleRate, nil
}

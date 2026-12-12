package audio

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

type WAV struct {
	SampleRate uint32
	Samples    []int16
}

func ReadWAV(r io.Reader) (*WAV, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxWAVBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxWAVBytes {
		return nil, fmt.Errorf("WAV is larger than %d bytes", MaxWAVBytes)
	}

	if len(data) < 12 || string(data[0:4]) != "RIFF" ||
		string(data[8:12]) != "WAVE" {
		return nil, errors.New("invalid WAV/RIFF header")
	}

	// RIFF size counts everything after the 8-byte tag. A size past the real
	// end of the file is a truncated file (including the 0xFFFFFFFF placeholder
	// some streaming writers leave behind).
	riffSize := binary.LittleEndian.Uint32(data[4:8])
	if riffSize < 4 || uint64(riffSize) > uint64(len(data)-8) {
		return nil, fmt.Errorf(
			"RIFF size %d does not match the %d byte file", riffSize, len(data))
	}

	var sampleRate uint32
	var channels uint16
	var bitsPerSample uint16
	var audioFormat uint16
	var pcmData []byte
	var foundFmt, foundData bool

	for pos := 12; pos+8 <= len(data); {
		chunkID := string(data[pos : pos+4])
		chunkSize := binary.LittleEndian.Uint32(data[pos+4 : pos+8])
		body := pos + 8

		if uint64(chunkSize) > uint64(len(data)-body) {
			return nil, fmt.Errorf(
				"invalid %s chunk size %d", chunkID, chunkSize)
		}

		chunk := data[body : body+int(chunkSize)]

		pos = body + int(chunkSize)
		if chunkSize%2 != 0 {
			pos++ // chunks are word aligned, the pad byte is not part of the data
		}

		switch chunkID {
		case "fmt ":
			if foundFmt {
				return nil, errors.New("duplicate fmt chunk")
			}
			if chunkSize < 16 {
				return nil, errors.New("invalid WAV fmt chunk")
			}
			audioFormat = binary.LittleEndian.Uint16(chunk[0:2])
			channels = binary.LittleEndian.Uint16(chunk[2:4])
			sampleRate = binary.LittleEndian.Uint32(chunk[4:8])
			bitsPerSample = binary.LittleEndian.Uint16(chunk[14:16])
			foundFmt = true

		case "data":
			if foundData {
				return nil, errors.New("duplicate data chunk")
			}
			pcmData = chunk
			foundData = true
		}
	}

	if !foundFmt || !foundData {
		return nil, errors.New("WAV must contain fmt and data chunks")
	}
	if audioFormat != 1 {
		return nil, errors.New("only PCM WAV is supported")
	}
	if channels != 1 {
		return nil, errors.New("only mono WAV is supported")
	}
	if bitsPerSample != 16 {
		return nil, errors.New("only 16-bit WAV is supported")
	}
	if sampleRate == 0 || sampleRate > MaxSampleRate {
		return nil, fmt.Errorf(
			"invalid sample rate %d Hz, the limit is %d Hz",
			sampleRate, MaxSampleRate)
	}
	if len(pcmData)%2 != 0 {
		return nil, errors.New("invalid PCM data length")
	}
	if frames := len(pcmData) / 2; frames > MaxMixFrames {
		return nil, fmt.Errorf(
			"WAV holds %d samples, the limit is %d",
			frames, MaxMixFrames)
	}

	samples := make([]int16, len(pcmData)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(pcmData[i*2:]))
	}

	return &WAV{
		SampleRate: sampleRate,
		Samples:    samples,
	}, nil
}

func WriteWAV(w io.Writer, wav *WAV) error {
	if wav == nil || wav.SampleRate == 0 || wav.SampleRate > MaxSampleRate {
		return errors.New("invalid WAV data")
	}
	// Keeps both size fields written below inside uint32.
	if len(wav.Samples) > MaxMixFrames {
		return fmt.Errorf(
			"WAV holds %d samples, the limit is %d",
			len(wav.Samples), MaxMixFrames)
	}

	var pcm bytes.Buffer
	for _, sample := range wav.Samples {
		if err := binary.Write(&pcm, binary.LittleEndian, sample); err != nil {
			return err
		}
	}

	dataSize := uint32(pcm.Len())
	riffSize := uint32(36) + dataSize

	var out bytes.Buffer
	out.WriteString("RIFF")
	binary.Write(&out, binary.LittleEndian, riffSize)
	out.WriteString("WAVE")

	out.WriteString("fmt ")
	binary.Write(&out, binary.LittleEndian, uint32(16))
	binary.Write(&out, binary.LittleEndian, uint16(1))
	binary.Write(&out, binary.LittleEndian, uint16(1))
	binary.Write(&out, binary.LittleEndian, wav.SampleRate)
	binary.Write(&out, binary.LittleEndian, wav.SampleRate*2)
	binary.Write(&out, binary.LittleEndian, uint16(2))
	binary.Write(&out, binary.LittleEndian, uint16(16))

	out.WriteString("data")
	binary.Write(&out, binary.LittleEndian, dataSize)
	out.Write(pcm.Bytes())

	if _, err := io.Copy(w, &out); err != nil {
		return fmt.Errorf("write WAV: %w", err)
	}
	return nil
}

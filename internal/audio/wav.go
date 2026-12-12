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
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}

	if len(data) < 12 || string(data[0:4]) != "RIFF" ||
		string(data[8:12]) != "WAVE" {
		return nil, errors.New("invalid WAV/RIFF header")
	}

	var sampleRate uint32
	var channels uint16
	var bitsPerSample uint16
	var audioFormat uint16
	var pcmData []byte
	var foundFmt, foundData bool

	for pos := 12; pos+8 <= len(data); {
		chunkID := string(data[pos : pos+4])
		chunkSize := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		pos += 8

		if chunkSize < 0 || chunkSize > len(data)-pos {
			return nil, errors.New("invalid WAV chunk size")
		}

		chunk := data[pos : pos+chunkSize]

		switch chunkID {
		case "fmt ":
			if chunkSize < 16 {
				return nil, errors.New("invalid WAV fmt chunk")
			}
			audioFormat = binary.LittleEndian.Uint16(chunk[0:2])
			channels = binary.LittleEndian.Uint16(chunk[2:4])
			sampleRate = binary.LittleEndian.Uint32(chunk[4:8])
			bitsPerSample = binary.LittleEndian.Uint16(chunk[14:16])
			foundFmt = true

		case "data":
			pcmData = append([]byte(nil), chunk...)
			foundData = true
		}

		pos += chunkSize
		if chunkSize%2 != 0 {
			pos++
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
	if sampleRate == 0 {
		return nil, errors.New("invalid sample rate")
	}
	if len(pcmData)%2 != 0 {
		return nil, errors.New("invalid PCM data length")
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
	if wav == nil || wav.SampleRate == 0 {
		return errors.New("invalid WAV data")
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

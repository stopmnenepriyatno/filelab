package audio

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func ProcessFiles(paths []string, offsetsReader io.Reader) (*WAV, *MixReport, error) {
	if len(paths) < 2 || len(paths) > 5 {
		return nil, nil, errors.New("expected from 2 to 5 WAV files")
	}

	var offsets []int

	// The reader is user supplied, so at most MaxOffsetsJSONBytes+1 bytes are
	// taken from it; the extra byte tells "exactly at the limit" from "over the
	// limit" without buffering an endless stream.
	payload, err := io.ReadAll(
		io.LimitReader(offsetsReader, MaxOffsetsJSONBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read offsets: %w", err)
	}
	if len(payload) > MaxOffsetsJSONBytes {
		return nil, nil, fmt.Errorf(
			"offsets JSON is larger than %d bytes", MaxOffsetsJSONBytes)
	}

	decoder := json.NewDecoder(bytes.NewReader(payload))
	if err := decoder.Decode(&offsets); err != nil {
		return nil, nil, fmt.Errorf("decode offsets: %w", err)
	}

	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != nil {
		if !errors.Is(err, io.EOF) {
			return nil, nil, fmt.Errorf("decode offsets: %w", err)
		}
	} else {
		return nil, nil, errors.New("unexpected data after offsets JSON")
	}

	if len(offsets) != len(paths) {
		return nil, nil, errors.New("number of offsets must match number of WAV files")
	}

	// Checked before reading any audio: an offset beyond the result limit would
	// otherwise make us decode up to 5 files for nothing.
	for i, offset := range offsets {
		if offset < 0 {
			return nil, nil, fmt.Errorf(
				"offset for %s must not be negative, got %d",
				filepath.Base(paths[i]), offset)
		}
		if offset >= MaxMixFrames {
			return nil, nil, fmt.Errorf(
				"offset for %s (%d) is above the %d frame limit",
				filepath.Base(paths[i]), offset, MaxMixFrames)
		}
	}

	tracks := make([]Track, 0, len(paths))
	var sampleRate uint32

	for i, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			return nil, nil, fmt.Errorf("open %s: %w", path, err)
		}

		wav, readErr := ReadWAV(file)
		closeErr := file.Close()

		if readErr != nil {
			return nil, nil, fmt.Errorf("read %s: %w", path, readErr)
		}
		if closeErr != nil {
			return nil, nil, fmt.Errorf("close %s: %w", path, closeErr)
		}

		if i == 0 {
			sampleRate = wav.SampleRate
		} else if wav.SampleRate != sampleRate {
			return nil, nil, fmt.Errorf(
				"sample rate mismatch: %s has %d Hz, expected %d Hz",
				filepath.Base(path), wav.SampleRate, sampleRate,
			)
		}

		tracks = append(tracks, Track{
			Name:    filepath.Base(path),
			Samples: wav.Samples,
			Offset:  offsets[i],
		})
	}

	return Mix(sampleRate, tracks)
}

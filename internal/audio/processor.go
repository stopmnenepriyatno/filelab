package audio

import (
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

	decoder := json.NewDecoder(offsetsReader)
	if err := decoder.Decode(&offsets); err != nil {
		return nil, nil, fmt.Errorf("decode offsets: %w", err)
	}

	var extra interface{}
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, nil, errors.New("unexpected data after offsets JSON")
	}

	if len(offsets) != len(paths) {
		return nil, nil, errors.New("number of offsets must match number of WAV files")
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

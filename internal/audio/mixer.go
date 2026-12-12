package audio

import (
	"errors"
	"fmt"
)

type Track struct {
	Name    string
	Samples []int16
	Offset  int
}

type TrackReport struct {
	Name   string `json:"name"`
	Offset int    `json:"offset"`
	Frames int    `json:"frames"`
}

type MixReport struct {
	SampleRate uint32        `json:"sampleRate"`
	Length     int           `json:"length"`
	Clipped    int           `json:"clipped"`
	Tracks     []TrackReport `json:"tracks"`
}

func Mix(sampleRate uint32, tracks []Track) (*WAV, *MixReport, error) {
	if sampleRate == 0 {
		return nil, nil, errors.New("sample rate must be positive")
	}
	if len(tracks) < 2 || len(tracks) > 5 {
		return nil, nil, errors.New("expected from 2 to 5 tracks")
	}

	maxLength := 0

	for _, track := range tracks {
		if track.Offset < 0 {
			return nil, nil, fmt.Errorf("negative offset for track %q", track.Name)
		}
		if len(track.Samples) > int(^uint(0)>>1)-track.Offset {
			return nil, nil, errors.New("result length overflow")
		}
		end := track.Offset + len(track.Samples)
		if end > maxLength {
			maxLength = end
		}
	}

	sums := make([]int64, maxLength)
	report := &MixReport{
		SampleRate: sampleRate,
		Length:     maxLength,
		Tracks:     make([]TrackReport, 0, len(tracks)),
	}

	for _, track := range tracks {
		report.Tracks = append(report.Tracks, TrackReport{
			Name:   track.Name,
			Offset: track.Offset,
			Frames: len(track.Samples),
		})

		for i, sample := range track.Samples {
			position := track.Offset + i
			sums[position] += int64(sample)
		}
	}

	result := make([]int16, maxLength)

	for i, sum := range sums {
		if sum > 32767 {
			result[i] = 32767
			report.Clipped++
		} else if sum < -32768 {
			result[i] = -32768
			report.Clipped++
		} else {
			result[i] = int16(sum)
		}
	}

	return &WAV{
		SampleRate: sampleRate,
		Samples:    result,
	}, report, nil
}

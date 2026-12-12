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
	if sampleRate == 0 || sampleRate > MaxSampleRate {
		return nil, nil, fmt.Errorf(
			"частота дискретизации %d Гц вне поддерживаемого диапазона 1..%d Гц",
			sampleRate, MaxSampleRate)
	}
	if len(tracks) < 2 || len(tracks) > 5 {
		return nil, nil, errors.New("ожидалось от 2 до 5 дорожек")
	}

	maxLength := 0

	for _, track := range tracks {
		if track.Offset < 0 {
			return nil, nil, fmt.Errorf("отрицательное смещение у дорожки %q", track.Name)
		}
		// Записано вычитанием: offset+frames дало бы переполнение даже int64 для
		// смещения близкого к math.MaxInt. Обе границы далеко от максимума int,
		// поэтому maxLength остаётся выделяемым.
		if track.Offset >= MaxMixFrames ||
			len(track.Samples) > MaxMixFrames-track.Offset {
			return nil, nil, fmt.Errorf(
				"дорожка %q со смещением %d и %d отсчётами превышает предел %d отсчётов",
				track.Name, track.Offset, len(track.Samples), MaxMixFrames)
		}
		if end := track.Offset + len(track.Samples); end > maxLength {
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
			sums[position] += int64(sample) // 5 * 32768 с огромным запасом влезает в int64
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

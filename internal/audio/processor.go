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
		return nil, nil, errors.New("ожидается от 2 до 5 WAV-файлов")
	}

	var offsets []int

	// Поток задаёт пользователь, поэтому из него берётся не больше
	// MaxOffsetsJSONBytes+1 байт; лишний байт отличает «ровно на пределе» от
	// «за пределом» без буферизации бесконечного потока.
	payload, err := io.ReadAll(
		io.LimitReader(offsetsReader, MaxOffsetsJSONBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("не удалось прочитать смещения: %w", err)
	}
	if len(payload) > MaxOffsetsJSONBytes {
		return nil, nil, fmt.Errorf(
			"JSON-файл со смещениями больше %d байт", MaxOffsetsJSONBytes)
	}

	decoder := json.NewDecoder(bytes.NewReader(payload))
	if err := decoder.Decode(&offsets); err != nil {
		return nil, nil, fmt.Errorf("разбор смещений: %w", err)
	}

	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != nil {
		if !errors.Is(err, io.EOF) {
			return nil, nil, fmt.Errorf("разбор смещений: %w", err)
		}
	} else {
		return nil, nil, errors.New("данные после JSON-файла со смещениями")
	}

	if len(offsets) != len(paths) {
		return nil, nil, errors.New("количество смещений должно совпадать с количеством WAV-файлов")
	}

	// Проверяется до чтения звука: смещение за пределом результата иначе
	// заставило бы зря декодировать до 5 файлов.
	for i, offset := range offsets {
		if offset < 0 {
			return nil, nil, fmt.Errorf(
				"смещение для %s должно быть неотрицательным, получено %d",
				filepath.Base(paths[i]), offset)
		}
		if offset >= MaxMixFrames {
			return nil, nil, fmt.Errorf(
				"смещение для %s (%d) превышает предел %d отсчётов",
				filepath.Base(paths[i]), offset, MaxMixFrames)
		}
	}

	tracks := make([]Track, 0, len(paths))
	var sampleRate uint32

	for i, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			return nil, nil, fmt.Errorf("не удалось открыть %s: %w", path, err)
		}

		wav, readErr := ReadWAV(file)
		closeErr := file.Close()

		if readErr != nil {
			return nil, nil, fmt.Errorf("не удалось прочитать %s: %w", path, readErr)
		}
		if closeErr != nil {
			return nil, nil, fmt.Errorf("не удалось закрыть %s: %w", path, closeErr)
		}

		if i == 0 {
			sampleRate = wav.SampleRate
		} else if wav.SampleRate != sampleRate {
			return nil, nil, fmt.Errorf(
				"разные частоты дискретизации: у %s %d Гц, ожидалось %d Гц",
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

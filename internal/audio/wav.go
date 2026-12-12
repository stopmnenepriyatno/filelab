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
		return nil, fmt.Errorf("WAV-файл больше %d байт", MaxWAVBytes)
	}

	if len(data) < 12 || string(data[0:4]) != "RIFF" ||
		string(data[8:12]) != "WAVE" {
		return nil, errors.New("неверный заголовок WAV/RIFF")
	}

	// Размер RIFF считает всё после 8-байтовой метки и обязан описывать именно
	// этот файл: меньший — обрезанный файл или чужие байты после чанка RIFF
	// (ID3-теги, выравнивание секторами), больший — недостающие данные, и
	// заполнитель 0xFFFFFFFF от потоковых писателей тоже отвергается.
	// Укороченный путь: файлы с хвостом за чанком RIFF отвергаются; заменим
	// это на ">" (игнорировать хвостовые байты), только если реальные загрузки
	// начнут их приносить.
	riffSize := binary.LittleEndian.Uint32(data[4:8])
	if uint64(riffSize) != uint64(len(data))-8 {
		return nil, fmt.Errorf(
			"размер RIFF %d не совпадает с файлом из %d байт", riffSize, len(data))
	}

	// Чанки читаются только внутри чанка RIFF; снаружи ему ничего не
	// принадлежит, поэтому на riffEnd разбор и останавливается.
	riffEnd := 8 + int(riffSize)

	var sampleRate uint32
	var channels uint16
	var bitsPerSample uint16
	var audioFormat uint16
	var pcmData []byte
	var foundFmt, foundData bool

	pos := 12
	for pos+8 <= riffEnd {
		chunkID := string(data[pos : pos+4])
		chunkSize := binary.LittleEndian.Uint32(data[pos+4 : pos+8])
		body := pos + 8

		if uint64(chunkSize) > uint64(riffEnd-body) {
			return nil, fmt.Errorf(
				"размер чанка %s (%d) выходит за пределы чанка RIFF", chunkID, chunkSize)
		}

		chunk := data[body : body+int(chunkSize)]

		pos = body + int(chunkSize)
		if chunkSize%2 != 0 {
			// Чанки выровнены по словам, поэтому за чанком нечётного размера
			// обязан идти байт-выравнивания, всё ещё внутри чанка RIFF.
			if pos >= riffEnd {
				return nil, fmt.Errorf(
					"у чанка %s нечётного размера %d нет байта-выравнивания", chunkID, chunkSize)
			}
			pos++
		}

		switch chunkID {
		case "fmt ":
			if foundFmt {
				return nil, errors.New("повторяющийся чанк fmt")
			}
			if chunkSize < 16 {
				return nil, errors.New("неверный чанк fmt WAV-файла")
			}
			audioFormat = binary.LittleEndian.Uint16(chunk[0:2])
			channels = binary.LittleEndian.Uint16(chunk[2:4])
			sampleRate = binary.LittleEndian.Uint32(chunk[4:8])
			bitsPerSample = binary.LittleEndian.Uint16(chunk[14:16])
			foundFmt = true

		case "data":
			if foundData {
				return nil, errors.New("повторяющийся чанк data")
			}
			pcmData = chunk
			foundData = true
		}
	}

	// Правильно оформленный чанк RIFF — это последовательность чанков, ровно
	// его заполняющая. Остаток между последним чанком и концом RIFF означает
	// рассогласование размеров, поэтому файл отвергается вместо молчаливого
	// пропуска этих байтов.
	if pos != riffEnd {
		return nil, fmt.Errorf(
			"%d байт внутри чанка RIFF идут после последнего чанка", riffEnd-pos)
	}

	if !foundFmt || !foundData {
		return nil, errors.New("WAV-файл должен содержать чанки fmt и data")
	}
	if audioFormat != 1 {
		return nil, errors.New("поддерживается только PCM WAV")
	}
	if channels != 1 {
		return nil, errors.New("поддерживаются только монофонические WAV")
	}
	if bitsPerSample != 16 {
		return nil, errors.New("поддерживаются только 16-битные WAV")
	}
	if sampleRate == 0 || sampleRate > MaxSampleRate {
		return nil, fmt.Errorf(
			"недопустимая частота дискретизации %d Гц, предел — %d Гц",
			sampleRate, MaxSampleRate)
	}
	if len(pcmData)%2 != 0 {
		return nil, errors.New("неверная длина PCM-данных")
	}
	if frames := len(pcmData) / 2; frames > MaxMixFrames {
		return nil, fmt.Errorf(
			"WAV-файл содержит %d отсчётов, предел — %d",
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
		return errors.New("неверные данные WAV")
	}
	// Держит оба поля размера, записанные ниже, внутри uint32.
	if len(wav.Samples) > MaxMixFrames {
		return fmt.Errorf(
			"WAV-файл содержит %d отсчётов, предел — %d",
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
		return fmt.Errorf("запись WAV: %w", err)
	}
	return nil
}

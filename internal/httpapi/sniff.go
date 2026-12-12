package httpapi

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"filelab/internal/audio"
)

// maxSniffBytes ограничивает обход заголовка: fmt стоит по смещению 12 в
// любом обычном WAV, а файлы с метаданными LIST/INFO в начале остаются
// далеко под этим потолком. Файл, прячущий fmt за 64 КиБ чанков, здесь
// отвергается, хотя, может быть, и декодировался бы нормально — это
// сознательная плата: отвергнуть патологическое меньшинство при загрузке
// дешевле, чем перечитывать загрузки целиком, а авторитетом проверки
// остаётся worker.
const maxSniffBytes = 1 << 16

// sniffWAVHeader читает только таблицу чанков загруженного файла и
// возвращает частоту дискретизации моно PCM16 WAV. Он ничего не декодирует:
// дёшево отвечает на вопрос «похоже ли это на WAV, который мы можем
// свести», — а audio.ReadWAV worker'а остаётся авторитетом, проверяющим
// точность чанков, размер данных и содержимое отсчётов.
func sniffWAVHeader(filePath string) (sampleRate uint32, err error) {
	file, err := os.Open(filePath)
	if err != nil {
		return 0, fmt.Errorf("не удалось открыть загруженный файл: %w", err)
	}
	defer file.Close()

	buf := make([]byte, maxSniffBytes)
	n, readErr := io.ReadFull(file, buf)
	if readErr != nil &&
		!errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		return 0, fmt.Errorf("не удалось прочитать заголовок: %w", readErr)
	}
	buf = buf[:n]

	if len(buf) < 12 || string(buf[0:4]) != "RIFF" || string(buf[8:12]) != "WAVE" {
		return 0, errors.New("это не файл RIFF/WAVE")
	}

	// Обход останавливается на меньшем из заявленного конца RIFF и
	// фактически прочитанных байт; у обрезанного файла чанки кончаются, и он
	// попадает в ошибку «нет чанка fmt» ниже.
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
				return 0, errors.New("чанк fmt слишком мал")
			}
			if body+16 > limit {
				return 0, errors.New("чанк fmt обрезан в окне проверки")
			}
			return validateFmt(buf[body : body+16])
		}
		if id == "data" {
			// data вправе идти после чанков LIST/fact, но не после fmt в
			// принимаемых этим сервисом файлах; таблица с data вперёд — для
			// нас мусор, и сказать об этом рано полезнее для пользователя.
			return 0, errors.New("чанк data встречается раньше чанка fmt")
		}

		pos = body + size
		if size%2 != 0 {
			pos++ // байт-выравнивания по слову
		}
	}
	return 0, errors.New("чанк fmt не найден в начале файла")
}

// validateFmt читает фиксированную префикс-часть тела чанка fmt и
// отвергает всё, что этот сервис не может свести, повторяя проверки
// audio.ReadWAV.
func validateFmt(chunk []byte) (uint32, error) {
	format := binary.LittleEndian.Uint16(chunk[0:2])
	channels := binary.LittleEndian.Uint16(chunk[2:4])
	sampleRate := binary.LittleEndian.Uint32(chunk[4:8])
	bits := binary.LittleEndian.Uint16(chunk[14:16])

	switch {
	case format != 1:
		return 0, fmt.Errorf("поддерживается только PCM WAV, получен код формата %d", format)
	case channels != 1:
		return 0, fmt.Errorf("поддерживаются только монофонические WAV (1 канал), получено %d каналов", channels)
	case bits != 16:
		return 0, fmt.Errorf("поддерживаются только 16-битные WAV, получено %d бит", bits)
	case sampleRate == 0 || sampleRate > audio.MaxSampleRate:
		return 0, fmt.Errorf("частота дискретизации %d Гц вне диапазона 1..%d Гц",
			sampleRate, audio.MaxSampleRate)
	}
	return sampleRate, nil
}

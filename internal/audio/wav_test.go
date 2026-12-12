package audio

import (
	"bytes"
	"encoding/binary"
	"io"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestWAVRoundTrip(t *testing.T) {
	original := &WAV{
		SampleRate: 8000,
		Samples:    []int16{100, -100, 32767, -32768},
	}

	var buffer bytes.Buffer
	if err := WriteWAV(&buffer, original); err != nil {
		t.Fatal(err)
	}

	decoded, err := ReadWAV(&buffer)
	if err != nil {
		t.Fatal(err)
	}

	if decoded.SampleRate != original.SampleRate {
		t.Errorf("sample rate = %d, want %d",
			decoded.SampleRate, original.SampleRate)
	}

	if !reflect.DeepEqual(decoded.Samples, original.Samples) {
		t.Errorf("samples = %v, want %v",
			decoded.Samples, original.Samples)
	}
}

func TestReadWAVRejectsInvalidHeader(t *testing.T) {
	_, err := ReadWAV(bytes.NewReader([]byte("not a WAV file")))
	if err == nil {
		t.Fatal("expected an error")
	}
}

func le16(v uint16) string {
	b := make([]byte, 2)
	binary.LittleEndian.PutUint16(b, v)
	return string(b)
}

func le32(v uint32) string {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, v)
	return string(b)
}

func wavChunk(id string, body string) string {
	chunk := id + le32(uint32(len(body))) + body
	if len(body)%2 != 0 {
		chunk += "\x00" // чанки выровнены по словам, байт-выравнивание не учитывается
	}
	return chunk
}

func fmtBody(sampleRate uint32, channels, bits, format uint16) string {
	blockAlign := uint32(channels) * uint32(bits) / 8
	return le16(format) + le16(channels) + le32(sampleRate) +
		le32(sampleRate*blockAlign) + le16(uint16(blockAlign)) + le16(bits)
}

func wavFile(chunks ...string) []byte {
	body := "WAVE" + strings.Join(chunks, "")
	return []byte("RIFF" + le32(uint32(len(body))) + body)
}

func pcmBody() string {
	return le16(100) + le16(32767) + le16(0xFF9C)
}

func validWAV() []byte {
	return wavFile(wavChunk("fmt ", fmtBody(8000, 1, 16, 1)), wavChunk("data", pcmBody()))
}

func TestReadWAVSkipsOddSizedChunks(t *testing.T) {
	file := wavFile(
		wavChunk("JUNK", "x"),
		wavChunk("LIST", "xxxx"),
		wavChunk("fact", "xxxxx"),
		wavChunk("fmt ", fmtBody(22050, 1, 16, 1)),
		wavChunk("data", pcmBody()),
		wavChunk("JUNK", "xx"),
	)

	decoded, err := ReadWAV(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}

	if decoded.SampleRate != 22050 {
		t.Errorf("sample rate = %d, want 22050", decoded.SampleRate)
	}

	want := []int16{100, 32767, -100}
	if !reflect.DeepEqual(decoded.Samples, want) {
		t.Errorf("samples = %v, want %v", decoded.Samples, want)
	}
}

func TestReadWAVRejectsDamagedFiles(t *testing.T) {
	badRIFFSize := func(size uint32) []byte {
		file := validWAV()
		binary.LittleEndian.PutUint32(file[4:8], size)
		return file
	}

	cut := func(n int) []byte { return validWAV()[:n] }

	tests := []struct {
		name string
		data []byte
	}{
		{"empty file", nil},
		{"short header", []byte("RIFFjunk")},
		{"no chunks", wavFile()},
		{"missing data chunk", wavFile(wavChunk("fmt ", fmtBody(8000, 1, 16, 1)))},
		{"missing fmt chunk", wavFile(wavChunk("data", "\x64\x00"))},
		{"fmt shorter than 16 bytes", wavFile(
			wavChunk("fmt ", "\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00"),
			wavChunk("data", "\x64\x00"))},
		{"odd PCM length", wavFile(
			wavChunk("fmt ", fmtBody(8000, 1, 16, 1)),
			wavChunk("data", "\x64\x00\x9c"))},
		{"data chunk size past EOF", lyingDataChunk()},
		{"RIFF size past EOF", badRIFFSize(uint32(len(validWAV()) + 100))},
		{"RIFF size placeholder", badRIFFSize(0xFFFFFFFF)},
		{"RIFF size zero", badRIFFSize(0)},
		{"truncated in fmt", cut(20)},
		{"truncated in data", cut(len(validWAV()) - 1)},
		{"IEEE float", wavFile(wavChunk("fmt ", fmtBody(8000, 1, 16, 3)),
			wavChunk("data", "\x64\x00"))},
		{"stereo", wavFile(wavChunk("fmt ", fmtBody(8000, 2, 16, 1)),
			wavChunk("data", "\x64\x00"))},
		{"8 bit", wavFile(wavChunk("fmt ", fmtBody(8000, 1, 8, 1)),
			wavChunk("data", "\x64\x00"))},
		{"24 bit", wavFile(wavChunk("fmt ", fmtBody(8000, 1, 24, 1)),
			wavChunk("data", "\x64\x00"))},
		{"zero sample rate", wavFile(wavChunk("fmt ", fmtBody(0, 1, 16, 1)),
			wavChunk("data", "\x64\x00"))},
		{"sample rate above limit", wavFile(
			wavChunk("fmt ", fmtBody(MaxSampleRate+1, 1, 16, 1)),
			wavChunk("data", "\x64\x00"))},
		{"two fmt chunks", wavFile(
			wavChunk("fmt ", fmtBody(8000, 1, 16, 1)),
			wavChunk("fmt ", fmtBody(8000, 1, 16, 1)),
			wavChunk("data", "\x64\x00"))},
		{"two data chunks", wavFile(
			wavChunk("fmt ", fmtBody(8000, 1, 16, 1)),
			wavChunk("data", "\x64\x00"),
			wavChunk("data", "\x64\x00"))},
		{"trailing garbage", append(validWAV(), []byte("garbage!")...)},
		{"trailing pad byte", append(validWAV(), 0)},
		{"trailing sector padding", append(validWAV(), make([]byte, 454)...)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := ReadWAV(bytes.NewReader(test.data)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

// Чанк RIFF и есть файл: чанк, залезающий за его конец, и дописанные после
// него байты — повреждённый вход, а не то, что можно пропустить.
func TestReadWAVRejectsDataOutsideTheRIFFChunk(t *testing.T) {
	_, err := ReadWAV(bytes.NewReader(lyingDataChunk()))
	if err == nil {
		t.Fatal("expected an error for a chunk crossing the RIFF end")
	}
	if !strings.Contains(err.Error(), "RIFF") {
		t.Errorf("error = %v, want one about the RIFF chunk", err)
	}

	// 454 байта после чанка RIFF, например выравнивание секторами или
	// дописанный тег.
	withTrailer := append(validWAV(), make([]byte, 454)...)
	if _, err := ReadWAV(bytes.NewReader(withTrailer)); err == nil {
		t.Fatal("expected an error for bytes after the RIFF chunk")
	}
}

// Байты между последним чанком и концом чанка RIFF нельзя разобрать как
// заголовок чанка, поэтому их нельзя и пропускать, будто это выравнивание.
func TestReadWAVRejectsBytesAfterTheLastChunk(t *testing.T) {
	if _, err := ReadWAV(bytes.NewReader(wavWithTail(0))); err != nil {
		t.Fatalf("file without a tail: %v", err)
	}

	for n := 1; n <= 7; n++ {
		_, err := ReadWAV(bytes.NewReader(wavWithTail(n)))
		if err == nil {
			t.Errorf("%d bytes after the last chunk: accepted, want an error", n)
			continue
		}
		if !strings.Contains(err.Error(), "идут после последнего чанка") {
			t.Errorf("%d bytes after the last chunk: error = %v", n, err)
		}
	}
}

func TestReadWAVPadByteAfterOddSizedChunk(t *testing.T) {
	head := "WAVE" + wavChunk("fmt ", fmtBody(8000, 1, 16, 1)) +
		wavChunk("data", pcmBody())
	tail := "TAIL" + le32(1) + "x" // чанк нечётного размера в самом конце

	padded := []byte("RIFF" + le32(uint32(len(head+tail+"\x00"))) + head + tail + "\x00")
	if _, err := ReadWAV(bytes.NewReader(padded)); err != nil {
		t.Errorf("odd sized chunk with a pad byte: %v", err)
	}

	unpadded := []byte("RIFF" + le32(uint32(len(head+tail))) + head + tail)
	_, err := ReadWAV(bytes.NewReader(unpadded))
	if err == nil {
		t.Fatal("expected an error when the pad byte is missing")
	}
	if !strings.Contains(err.Error(), "байта-выравнивания") {
		t.Errorf("error = %v, want one about the missing pad byte", err)
	}
}

// Файл из одних нулевых байтов — это валидный заголовок, за которым идёт
// тишина, поэтому отказ обязан следовать за превышением лимита размера.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func silenceWAV(dataBytes int) []byte {
	body := "WAVE" + wavChunk("fmt ", fmtBody(8000, 1, 16, 1)) +
		"data" + le32(uint32(dataBytes))
	return []byte("RIFF" + le32(uint32(len(body)+dataBytes)) + body)
}

// Чанк data заявляет 1000 байт, тогда как чанк RIFF заканчивается на 2.
func lyingDataChunk() []byte {
	body := "WAVE" + wavChunk("fmt ", fmtBody(8000, 1, 16, 1)) +
		"data" + le32(1000) + "\x64\x00"
	return []byte("RIFF" + le32(uint32(len(body))) + body)
}

// wavWithTail строит WAV, у которого размер RIFF действительно покрывает n
// байт, которые не принадлежат ни одному чанку, то есть остаток лежит
// внутри заявленного чанка RIFF.
func wavWithTail(n int) []byte {
	body := "WAVE" + wavChunk("fmt ", fmtBody(8000, 1, 16, 1)) +
		wavChunk("data", pcmBody()) + "1234567"[:n]
	return []byte("RIFF" + le32(uint32(len(body))) + body)
}

func TestReadWAVRejectsOversizedFile(t *testing.T) {
	stream := io.MultiReader(
		bytes.NewReader(silenceWAV(MaxWAVBytes)),
		io.LimitReader(zeroReader{}, MaxWAVBytes),
	)

	_, err := ReadWAV(stream)
	if err == nil {
		t.Fatal("expected an error for a file above the size limit")
	}
	if !strings.Contains(err.Error(), strconv.Itoa(MaxWAVBytes)) {
		t.Errorf("error = %v, want it to mention the byte limit", err)
	}
}

func TestReadWAVRejectsTooManySamples(t *testing.T) {
	dataBytes := 2*MaxMixFrames + 4000 // остаётся под MaxWAVBytes
	stream := io.MultiReader(
		bytes.NewReader(silenceWAV(dataBytes)),
		io.LimitReader(zeroReader{}, int64(dataBytes)),
	)

	_, err := ReadWAV(stream)
	if err == nil {
		t.Fatal("expected an error for a track longer than the frame limit")
	}
	if !strings.Contains(err.Error(), "отсчётов") {
		t.Errorf("error = %v, want one about the sample limit", err)
	}
}

func TestWriteWAVRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name string
		wav  *WAV
	}{
		{"nil", nil},
		{"zero sample rate", &WAV{SampleRate: 0, Samples: []int16{1}}},
		{"sample rate above limit", &WAV{SampleRate: MaxSampleRate + 1}},
		{"samples above limit", &WAV{SampleRate: 8000, Samples: make([]int16, MaxMixFrames+1)}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := WriteWAV(io.Discard, test.wav); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestWriteWAVStaysInsideTheReadLimit(t *testing.T) {
	var buffer bytes.Buffer
	if err := WriteWAV(&buffer, &WAV{SampleRate: 8000, Samples: make([]int16, MaxMixFrames)}); err != nil {
		t.Fatal(err)
	}

	if buffer.Len() > MaxWAVBytes {
		t.Errorf("written %d bytes, the read limit is %d", buffer.Len(), MaxWAVBytes)
	}
}

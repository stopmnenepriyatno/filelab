package audio

import (
	"bytes"
	"reflect"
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

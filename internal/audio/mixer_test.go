package audio

import (
	"reflect"
	"testing"
)

func TestMixControlExample(t *testing.T) {
	tracks := []Track{
		{Name: "a.wav", Samples: []int16{100, -100, 100}, Offset: 0},
		{Name: "b.wav", Samples: []int16{50, 50}, Offset: 1},
	}

	result, report, err := Mix(8000, tracks)
	if err != nil {
		t.Fatal(err)
	}

	expected := []int16{100, -50, 150}
	if !reflect.DeepEqual(result.Samples, expected) {
		t.Fatalf("samples = %v, want %v", result.Samples, expected)
	}
	if report.Length != 3 {
		t.Errorf("length = %d, want 3", report.Length)
	}
	if report.Clipped != 0 {
		t.Errorf("clipped = %d, want 0", report.Clipped)
	}
}

func TestMixPositiveClipping(t *testing.T) {
	tracks := []Track{
		{Name: "a.wav", Samples: []int16{32767}},
		{Name: "b.wav", Samples: []int16{32767}},
	}

	result, report, err := Mix(8000, tracks)
	if err != nil {
		t.Fatal(err)
	}

	if result.Samples[0] != 32767 {
		t.Errorf("sample = %d, want 32767", result.Samples[0])
	}
	if report.Clipped != 1 {
		t.Errorf("clipped = %d, want 1", report.Clipped)
	}
}

func TestMixNegativeClipping(t *testing.T) {
	tracks := []Track{
		{Name: "a.wav", Samples: []int16{-32768}},
		{Name: "b.wav", Samples: []int16{-32768}},
	}

	result, report, err := Mix(8000, tracks)
	if err != nil {
		t.Fatal(err)
	}

	if result.Samples[0] != -32768 {
		t.Errorf("sample = %d, want -32768", result.Samples[0])
	}
	if report.Clipped != 1 {
		t.Errorf("clipped = %d, want 1", report.Clipped)
	}
}

func TestMixRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name   string
		rate   uint32
		tracks []Track
	}{
		{
			name:   "zero sample rate",
			rate:   0,
			tracks: []Track{{}, {}},
		},
		{
			name:   "one track",
			rate:   8000,
			tracks: []Track{{}},
		},
		{
			name: "negative offset",
			rate: 8000,
			tracks: []Track{
				{Offset: -1},
				{},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := Mix(test.rate, test.tracks)
			if err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

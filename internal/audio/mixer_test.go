package audio

import (
	"math"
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

func TestMixRejectsInvalidTrackCount(t *testing.T) {
	for _, count := range []int{0, 1, 6, 7} {
		tracks := make([]Track, count)
		if _, _, err := Mix(8000, tracks); err == nil {
			t.Errorf("%d tracks: expected an error", count)
		}
	}
}

func TestMixAcceptsTwoAndFiveTracks(t *testing.T) {
	for _, count := range []int{2, 5} {
		tracks := make([]Track, count)
		for i := range tracks {
			tracks[i] = Track{Name: "t.wav", Samples: []int16{100}}
		}

		result, report, err := Mix(8000, tracks)
		if err != nil {
			t.Fatalf("%d tracks: %v", count, err)
		}
		if report.Length != 1 || !reflect.DeepEqual(result.Samples, []int16{int16(100 * count)}) {
			t.Errorf("%d tracks: samples = %v, length = %d",
				count, result.Samples, report.Length)
		}
	}
}

// Если ограничивать значения после каждой дорожки вместо одного
// ограничения после суммирования всех дорожек, здесь получилось бы
// 32767-20000 = 12767 — именно это и просит показать курсовая.
func TestMixClipsOnlyAfterSummingAllTracks(t *testing.T) {
	tracks := []Track{
		{Name: "a.wav", Samples: []int16{20000}},
		{Name: "b.wav", Samples: []int16{20000}},
		{Name: "c.wav", Samples: []int16{-20000}},
	}

	result, report, err := Mix(8000, tracks)
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(result.Samples, []int16{20000}) {
		t.Errorf("samples = %v, want [20000]", result.Samples)
	}
	if report.Clipped != 0 {
		t.Errorf("clipped = %d, want 0", report.Clipped)
	}
}

func TestMixClipsFiveMaxTracks(t *testing.T) {
	tracks := make([]Track, 5)
	for i := range tracks {
		tracks[i] = Track{Name: "max.wav", Samples: []int16{32767}}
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

func TestMixClipBoundaries(t *testing.T) {
	tests := []struct {
		name    string
		a, b    int16
		want    int16
		clipped int
	}{
		{"exactly max", 16383, 16384, 32767, 0},
		{"one over max", 16384, 16384, 32767, 1},
		{"exactly min", -16384, -16384, -32768, 0},
		{"one under min", -16384, -16385, -32768, 1},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tracks := []Track{
				{Name: "a.wav", Samples: []int16{test.a}},
				{Name: "b.wav", Samples: []int16{test.b}},
			}

			result, report, err := Mix(8000, tracks)
			if err != nil {
				t.Fatal(err)
			}
			if result.Samples[0] != test.want {
				t.Errorf("sample = %d, want %d", result.Samples[0], test.want)
			}
			if report.Clipped != test.clipped {
				t.Errorf("clipped = %d, want %d", report.Clipped, test.clipped)
			}
		})
	}
}

func TestMixFillsMissingPartsWithZeros(t *testing.T) {
	tracks := []Track{
		{Name: "a.wav", Samples: []int16{10, 20}, Offset: 0},
		{Name: "b.wav", Samples: []int16{30}, Offset: 4},
	}

	result, report, err := Mix(8000, tracks)
	if err != nil {
		t.Fatal(err)
	}

	want := []int16{10, 20, 0, 0, 30}
	if !reflect.DeepEqual(result.Samples, want) {
		t.Errorf("samples = %v, want %v", result.Samples, want)
	}
	if report.Length != len(want) {
		t.Errorf("length = %d, want %d", report.Length, len(want))
	}
	if report.Tracks[1].Offset != 4 || report.Tracks[1].Frames != 1 {
		t.Errorf("track report = %+v, want offset 4 and 1 frame", report.Tracks[1])
	}
}

func TestMixEmptyTracksProduceEmptyResult(t *testing.T) {
	result, report, err := Mix(8000, []Track{{Name: "a.wav"}, {Name: "b.wav"}})
	if err != nil {
		t.Fatal(err)
	}
	if report.Length != 0 || len(result.Samples) != 0 || report.Clipped != 0 {
		t.Errorf("length = %d, samples = %v, clipped = %d",
			report.Length, result.Samples, report.Clipped)
	}
}

func TestMixRejectsOutOfRangeOffsets(t *testing.T) {
	tests := []struct {
		name   string
		offset int
	}{
		{"negative", -1},
		{"at the frame limit", MaxMixFrames},
		{"above the frame limit", MaxMixFrames + 1},
		{"max int", math.MaxInt},
		{"max int minus one", math.MaxInt - 1},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tracks := []Track{
				{Name: "a.wav", Samples: []int16{1, 2, 3}, Offset: test.offset},
				{Name: "b.wav", Samples: []int16{1}, Offset: 0},
			}

			if _, _, err := Mix(8000, tracks); err == nil {
				t.Fatalf("offset %d: expected an error", test.offset)
			}
		})
	}
}

func TestMixAcceptsResultExactlyAtTheLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates the whole 160 MB timeline")
	}

	tracks := []Track{
		{Name: "a.wav", Samples: []int16{1}},
		{Name: "b.wav", Samples: []int16{2}, Offset: MaxMixFrames - 1},
	}

	result, report, err := Mix(8000, tracks)
	if err != nil {
		t.Fatal(err)
	}

	if report.Length != MaxMixFrames || len(result.Samples) != MaxMixFrames {
		t.Fatalf("length = %d, want %d", report.Length, MaxMixFrames)
	}
	if result.Samples[0] != 1 || result.Samples[MaxMixFrames-1] != 2 {
		t.Error("the first and the last sample must be kept")
	}
}

func TestMixRejectsSampleRateAboveLimit(t *testing.T) {
	tracks := []Track{{Name: "a.wav"}, {Name: "b.wav"}}

	if _, _, err := Mix(MaxSampleRate+1, tracks); err == nil {
		t.Fatal("expected an error")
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

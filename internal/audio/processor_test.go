package audio

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestProcessTopic11Fixtures(t *testing.T) {
	fixtures := filepath.Join("..", "..", "tests", "fixtures", "11")

	offsets, err := os.Open(filepath.Join(fixtures, "offsets.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer offsets.Close()

	paths := []string{
		filepath.Join(fixtures, "a.wav"),
		filepath.Join(fixtures, "b.wav"),
	}

	result, report, err := ProcessFiles(paths, offsets)
	if err != nil {
		t.Fatal(err)
	}

	expected := []int16{100, -50, 150}
	if !reflect.DeepEqual(result.Samples, expected) {
		t.Errorf("samples = %v, want %v", result.Samples, expected)
	}

	if result.SampleRate != 8000 {
		t.Errorf("sample rate = %d, want 8000", result.SampleRate)
	}

	if report.Length != 3 {
		t.Errorf("length = %d, want 3", report.Length)
	}

	if report.Clipped != 0 {
		t.Errorf("clipped = %d, want 0", report.Clipped)
	}
}

func TestProcessRejectsWrongOffsetsCount(t *testing.T) {
	paths := []string{
		filepath.Join("..", "..", "tests", "fixtures", "11", "a.wav"),
		filepath.Join("..", "..", "tests", "fixtures", "11", "b.wav"),
	}

	_, _, err := ProcessFiles(paths, strings.NewReader("[0]"))
	if err == nil {
		t.Fatal("expected error for wrong offsets count")
	}
}

func TestProcessRejectsOversizedOffsetsJSON(t *testing.T) {
	// Valid JSON, but whitespace pushes it past the byte limit.
	offsets := strings.Repeat(" ", MaxOffsetsJSONBytes) + "[0, 1]"

	_, _, err := ProcessFiles(fixtureWAVs(), strings.NewReader(offsets))
	if err == nil {
		t.Fatal("expected an error for offsets JSON above the byte limit")
	}
	if !strings.Contains(err.Error(), strconv.Itoa(MaxOffsetsJSONBytes)) {
		t.Errorf("error = %v, want one naming the %d byte limit",
			err, MaxOffsetsJSONBytes)
	}
}

func TestProcessAcceptsOffsetsJSONJustUnderTheLimit(t *testing.T) {
	offsets := strings.Repeat(" ", MaxOffsetsJSONBytes-32) + "[0, 1]"

	result, _, err := ProcessFiles(fixtureWAVs(), strings.NewReader(offsets))
	if err != nil {
		t.Fatal(err)
	}

	want := []int16{100, -50, 150}
	if !reflect.DeepEqual(result.Samples, want) {
		t.Errorf("samples = %v, want %v", result.Samples, want)
	}
}

func TestProcessRejectsUnreadableOffsetsReader(t *testing.T) {
	_, _, err := ProcessFiles(fixtureWAVs(), errorReader{})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "read offsets") {
		t.Errorf("error = %v, want one about reading the offsets", err)
	}
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func fixtureWAVs() []string {
	dir := filepath.Join("..", "..", "tests", "fixtures", "11")
	return []string{
		filepath.Join(dir, "a.wav"),
		filepath.Join(dir, "b.wav"),
	}
}

func TestProcessRejectsMalformedOffsets(t *testing.T) {
	tests := []struct {
		name    string
		offsets string
	}{
		{"empty", ""},
		{"whitespace only", "   "},
		{"null", "null"},
		{"object", "{}"},
		{"nested arrays", "[[0],[1]]"},
		{"float offset", "[0, 1.5]"},
		{"string offset", "[0, \"1\"]"},
		{"negative offset", "[0, -1]"},
		{"offset outside int range", "[0, 99999999999999999999]"},
		{"offset at the frame limit", fmt.Sprintf("[0, %d]", MaxMixFrames)},
		{"too few offsets", "[0]"},
		{"too many offsets", "[0, 1, 2]"},
		{"truncated", "[0, 1"},
		{"trailing array", "[0, 1] [2]"},
		{"trailing null", "[0, 1] null"},
		{"trailing garbage", "[0, 1] nope"},
		{"larger than the limit", strings.Repeat(" ", MaxOffsetsJSONBytes+1) + "[0, 1]"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := ProcessFiles(fixtureWAVs(), strings.NewReader(test.offsets))
			if err == nil {
				t.Fatalf("offsets %q: expected an error", test.offsets)
			}
		})
	}
}

// An offset beyond the result limit must be rejected before the audio is read.
func TestProcessRejectsOffsetAboveLimit(t *testing.T) {
	offsets := "[0, " + fmt.Sprint(MaxMixFrames) + "]"

	_, _, err := ProcessFiles([]string{"missing-one.wav", "missing-two.wav"},
		strings.NewReader(offsets))
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "frame limit") {
		t.Errorf("error = %v, want one about the frame limit", err)
	}
}

func TestProcessRejectsUnreadableWAVFiles(t *testing.T) {
	dir := t.TempDir()

	original, err := os.ReadFile(fixtureWAVs()[0])
	if err != nil {
		t.Fatal(err)
	}

	junkPath := filepath.Join(dir, "junk.wav")
	if err := os.WriteFile(junkPath, []byte("this is not a WAV file at all"), 0600); err != nil {
		t.Fatal(err)
	}

	truncatedPath := filepath.Join(dir, "truncated.wav")
	if err := os.WriteFile(truncatedPath, original[:len(original)/2], 0600); err != nil {
		t.Fatal(err)
	}

	dataOnlyPath := filepath.Join(dir, "data-without-fmt.wav")
	if err := os.WriteFile(dataOnlyPath, original[:12], 0600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		path string
	}{
		{"missing file", filepath.Join(dir, "nope.wav")},
		{"not a WAV", junkPath},
		{"truncated file", truncatedPath},
		{"header only", dataOnlyPath},
		{"empty path", ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			paths := []string{test.path, fixtureWAVs()[1]}

			_, _, err := ProcessFiles(paths, strings.NewReader("[0, 0]"))
			if err == nil {
				t.Fatalf("%s: expected an error", test.path)
			}
		})
	}
}

func TestProcessMixesOverAGap(t *testing.T) {
	result, report, err := ProcessFiles(fixtureWAVs(), strings.NewReader("[0, 4]"))
	if err != nil {
		t.Fatal(err)
	}

	want := []int16{100, -100, 100, 0, 50, 50}
	if !reflect.DeepEqual(result.Samples, want) {
		t.Errorf("samples = %v, want %v", result.Samples, want)
	}
	if report.Length != len(want) || report.Clipped != 0 {
		t.Errorf("length = %d, clipped = %d, want %d and 0",
			report.Length, report.Clipped, len(want))
	}
}

func TestProcessRejectsWrongTrackCount(t *testing.T) {
	one := fixtureWAVs()[:1]

	if _, _, err := ProcessFiles(one, strings.NewReader("[0]")); err == nil {
		t.Error("expected an error for a single file")
	}
	if _, _, err := ProcessFiles(nil, strings.NewReader("[]")); err == nil {
		t.Error("expected an error for no files")
	}
}

func TestProcessRejectsSampleRateMismatchOfThreeFiles(t *testing.T) {
	dir := t.TempDir()

	var paths []string
	rate := uint32(8000)
	for i := 0; i < 3; i++ {
		if i == 2 {
			rate = 11025
		}
		var buffer bytes.Buffer
		if err := WriteWAV(&buffer, &WAV{SampleRate: rate, Samples: []int16{1, 2}}); err != nil {
			t.Fatal(err)
		}

		path := filepath.Join(dir, fmt.Sprintf("t%d.wav", i))
		if err := os.WriteFile(path, buffer.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}

	if _, _, err := ProcessFiles(paths, strings.NewReader("[0, 0, 0]")); err == nil {
		t.Fatal("expected an error for a sample rate mismatch")
	}
}

func TestProcessRejectsInvalidOffsetsJSON(t *testing.T) {
	paths := []string{
		filepath.Join("..", "..", "tests", "fixtures", "11", "a.wav"),
		filepath.Join("..", "..", "tests", "fixtures", "11", "b.wav"),
	}

	_, _, err := ProcessFiles(paths, strings.NewReader("not-json"))
	if err == nil {
		t.Fatal("expected error for invalid offsets JSON")
	}
}

func TestProcessRejectsSampleRateMismatch(t *testing.T) {
	fixtures := filepath.Join("..", "..", "tests", "fixtures", "11")

	original, err := os.ReadFile(filepath.Join(fixtures, "a.wav"))
	if err != nil {
		t.Fatal(err)
	}

	var buffer bytes.Buffer
	err = WriteWAV(&buffer, &WAV{
		SampleRate: 16000,
		Samples:    []int16{100, 200, 300},
	})
	if err != nil {
		t.Fatal(err)
	}

	tempDir := t.TempDir()
	secondPath := filepath.Join(tempDir, "different-rate.wav")

	if err := os.WriteFile(secondPath, buffer.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}

	firstPath := filepath.Join(fixtures, "a.wav")
	if len(original) == 0 {
		t.Fatal("original WAV is empty")
	}

	paths := []string{firstPath, secondPath}
	offsets := strings.NewReader("[0, 0]")

	_, _, err = ProcessFiles(paths, offsets)
	if err == nil {
		t.Fatal("expected error for different sample rates")
	}
}

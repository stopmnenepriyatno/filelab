package audio

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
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

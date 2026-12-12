package audio

// Every limit below is derived from one knob: MaxMixFrames.
//
// A mix allocates one int64 accumulator plus one int16 output sample per
// result frame, i.e. 10 bytes per frame, so 16 000 000 frames stay under
// 160 MB for a single job; 5 decoded input tracks add up to 160 MB more,
// which is the peak of one job. 16 000 000 mono PCM16 frames are 32 MB of
// PCM: about 6.1 minutes at 44.1 kHz, 5.6 minutes at 48 kHz and 33 minutes
// at 8 kHz, which covers the tracks this course work expects.
//
// One input track can never be longer than the result, so MaxWAVBytes is the
// same payload (2 bytes per frame) plus 4 KiB for the RIFF header and any
// auxiliary chunks. The future HTTP layer must cap uploads with the same
// 32 MB; raise both together if longer audio has to be supported.
const (
	// MaxMixFrames is the longest mixed result (and the longest track) in frames.
	MaxMixFrames = 16_000_000

	// MaxWAVBytes is the largest WAV file read from disk or from an upload.
	MaxWAVBytes = 2*MaxMixFrames + 4096

	// MaxSampleRate is DXD (384 kHz), the highest rate in real use. Anything
	// above it is a corrupt header, and the byte rate written by WriteWAV
	// (sampleRate * 2) stays inside uint32.
	MaxSampleRate = 384_000

	// MaxOffsetsJSONBytes bounds the offsets JSON coming from the user: at
	// most 5 integers, so 1 MiB is generous and keeps the decoder buffered.
	MaxOffsetsJSONBytes = 1 << 20
)

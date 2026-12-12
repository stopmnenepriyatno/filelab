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
// auxiliary chunks. Raise MaxMixFrames alone if longer audio has to be
// supported, the other numbers follow it.
//
// These are internal limits of the audio module, not an upload policy: the
// HTTP layer has its own rules taken from the course work methodical notes,
// 10 MiB per file and 50 MiB for all files of one request. They are stricter
// than MaxWAVBytes, so whatever the HTTP layer accepts fits here as well, and
// the module still guards itself because it is given an io.Reader and cannot
// know what uploaded it.
const (
	// MaxMixFrames is the longest mixed result (and the longest track) in frames.
	MaxMixFrames = 16_000_000

	// MaxWAVBytes is the largest WAV file read from disk or from an upload.
	MaxWAVBytes = 2*MaxMixFrames + 4096

	// MaxSampleRate is DXD (384 kHz), the highest rate this service handles.
	// A higher rate is a legal WAV, it is simply outside the application: the
	// timeline, the report and the memory budget are sized for real rates.
	MaxSampleRate = 384_000

	// MaxOffsetsJSONBytes bounds the offsets JSON read from the user: at most
	// 5 integers, so 1 MiB is generous, and the payload is bounded instead of
	// being streamed from an unbounded reader.
	MaxOffsetsJSONBytes = 1 << 20
)

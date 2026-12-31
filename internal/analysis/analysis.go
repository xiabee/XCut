// Package analysis runs baseline media analyzers (FFmpeg-based) and manages
// analysis result caching.
//
// Design notes:
//   - Coarse-to-fine: analyzers sample at config frame_sample_fps (default 2)
//     on a downscaled stream (config analysis_width, default 640). No full-fps
//     or full-resolution decode ever happens here (PERFORMANCE.md).
//   - Determinism: identical input + config ⇒ byte-identical result JSON.
//   - Analyzers are separate ffmpeg passes per stream type (video/audio) and
//     are the future insertion point for Rust/AI workers (ARCHITECTURE.md).
package analysis

import (
	"context"
	"log/slog"
	"time"

	"github.com/xiabee/XCut/internal/media"
)

// Sample is one measurement at media time T seconds.
type Sample struct {
	T float64 `json:"t"`
	V float64 `json:"v"`
}

// FeatureTrack is a named time series over media time.
type FeatureTrack struct {
	Analyzer string   `json:"analyzer"`
	Version  int      `json:"version"`
	Kind     string   `json:"kind"` // e.g. frame_diff, audio_rms_db
	Unit     string   `json:"unit"`
	Samples  []Sample `json:"samples"`
}

// Result is the full analysis artifact for one asset (cached on disk).
type Result struct {
	Fingerprint string         `json:"fingerprint"`
	DurationSec float64        `json:"duration_s"`
	Tracks      []FeatureTrack `json:"tracks"`
}

// Options controls analyzer execution.
type Options struct {
	Tools         media.Tools
	SampleFPS     float64 // analysis sampling rate
	AnalysisWidth int     // downscaled analysis width
	// UseProxy marks results computed from a generated low-res proxy. It is
	// part of the cache key: proxy and original analysis never cross-serve.
	UseProxy bool
	// AudioPath is the file the audio analyzers decode instead of path. The
	// pipeline sets it to the original asset whenever path is a generated
	// proxy: the proxy's audio is 96k AAC, which softens the transients onset
	// detection is built on and shifts absolute RMS levels, while decoding
	// audio from the source is cheap — measured 0.205-0.238 s per 60 s from a
	// 720p original against 0.185-0.191 s from its 360p proxy (+0.02 s; the
	// 2027-01-01 row of PERFORMANCE.md). Empty = path itself (an unproxied
	// analysis or a test).
	AudioPath string
	// CallTimeout bounds each individual analyzer execution (an ffmpeg
	// process that hangs must not pin a worker slot forever). 0 disables
	// the per-call cap — the job context still applies.
	CallTimeout time.Duration
	// PlayerSig enables the player-presence analyzer: set to the color
	// signature hash measured from the asset's player spot. Empty = no
	// presence track. The value feeds the cache key (ConfigKey.PlayerSig).
	PlayerSig string
	// PlayerSigMR is the multi-region model's hash, its own cache
	// namespace beside PlayerSig (ConfigKey.PlayerSigMR). Set exactly
	// when a band-model presence analyzer is in the list.
	PlayerSigMR string
}

// audioInput returns the file an audio analyzer should decode: the original
// source the pipeline supplied beside a proxy, or path when none was given.
func audioInput(opts Options, path string) string {
	if opts.AudioPath != "" {
		return opts.AudioPath
	}
	return path
}

// Analyzer is the pluggable analysis unit. Future Rust/AI workers implement
// the same shape (Name+Version+Analyze) over the process boundary.
type Analyzer interface {
	Name() string
	Version() int
	// Analyze produces zero or more feature tracks.
	Analyze(ctx context.Context, opts Options, path string, hasAudio bool, log *slog.Logger) ([]FeatureTrack, error)
}

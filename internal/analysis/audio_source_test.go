package analysis

import (
	"context"
	"math"
	"testing"

	"github.com/xiabee/XCut/internal/media"
	"github.com/xiabee/XCut/internal/testmedia"
)

// audioInput is the one rule every audio analyzer goes through: the original
// source the pipeline hands beside a proxy, else the path itself.
func TestAudioInputPrefersTheSuppliedSource(t *testing.T) {
	if got := audioInput(Options{}, "/proxy.mp4"); got != "/proxy.mp4" {
		t.Errorf("with no AudioPath the analyzer must read the path it was given, got %q", got)
	}
	if got := audioInput(Options{AudioPath: "/original.mov"}, "/proxy.mp4"); got != "/original.mov" {
		t.Errorf("AudioPath was ignored: got %q", got)
	}
}

// TestAudioAnalyzersDecodeTheSuppliedAudioSource pins the product behaviour
// end to end on real FFmpeg fixtures: when analysis runs on a generated proxy,
// the audio analyzers must decode the ORIGINAL asset's audio, not the proxy's
// 96k AAC track. The "proxy" fixture here is a silent file and the original is
// a burst train — if an analyzer reads the passed path, it measures silence;
// only reading Options.AudioPath finds the bursts.
func TestAudioAnalyzersDecodeTheSuppliedAudioSource(t *testing.T) {
	if !testmedia.HasFFmpeg() {
		t.Skip("ffmpeg not available")
	}
	root := t.TempDir()
	loud, err := testmedia.GenerateAudio(root, "original.m4a",
		"sine=frequency=440:duration=6,volume=volume='if(lt(mod(t,1),0.05),1,0.02)':eval=frame")
	if err != nil {
		t.Fatal(err)
	}
	quiet, err := testmedia.GenerateAudio(root, "proxy.m4a", "anullsrc=r=44100:cl=mono:d=6")
	if err != nil {
		t.Fatal(err)
	}
	tools := media.Tools{FFmpeg: "ffmpeg", FFprobe: "ffprobe", Threads: 1}
	logger := newTestLogger()

	// RMS: with AudioPath the 1 Hz burst train shows up as near-full-scale
	// windows; without it the silent proxy gives digital-silence windows.
	withSource := Options{Tools: tools, AudioPath: loud}
	proxyOnly := Options{Tools: tools}
	tracks, err := (AudioAnalyzer{}).Analyze(context.Background(), withSource, quiet, true, logger)
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 1 || len(tracks[0].Samples) == 0 {
		t.Fatalf("no RMS track: %+v", tracks)
	}
	loudMax := math.Inf(-1)
	for _, s := range tracks[0].Samples {
		if s.V > loudMax {
			loudMax = s.V
		}
	}
	// The burst train is 5% duty in 0.5 s windows, so its measured RMS sits
	// tens of dB below full scale; what the test needs is the gap to the
	// silent control, asserted below once both numbers are in hand.
	if loudMax < -50 {
		t.Errorf("AudioPath=loud on a silent path produced a quiet track (max %.1f dBFS) — the analyzer read the proxy, not the source", loudMax)
	}
	tracks, err = (AudioAnalyzer{}).Analyze(context.Background(), proxyOnly, quiet, true, logger)
	if err != nil {
		t.Fatal(err)
	}
	silentMax := math.Inf(-1)
	for _, s := range tracks[0].Samples {
		if s.V > silentMax {
			silentMax = s.V
		}
	}
	if silentMax > -60 {
		t.Errorf("control arm: the silent path measured %.1f dBFS, want digital silence", silentMax)
	}
	if loudMax-silentMax < 30 {
		t.Errorf("source vs proxy RMS differ by only %.1f dB (%.1f vs %.1f) — the read file did not change", loudMax-silentMax, loudMax, silentMax)
	}

	// Onset: the same switch must hold for the onset analyzer — bursts found
	// through AudioPath, none through the silent path.
	tracks, err = (AudioOnsetAnalyzer{}).Analyze(context.Background(), withSource, quiet, true, logger)
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 1 || len(tracks[0].Samples) < 4 {
		t.Fatalf("AudioPath=loud: %d onsets on a 6 s burst train, want at least 4", len(tracks[0].Samples))
	}
	tracks, err = (AudioOnsetAnalyzer{}).Analyze(context.Background(), proxyOnly, quiet, true, logger)
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 1 || len(tracks[0].Samples) != 0 {
		t.Errorf("control arm: %d onsets on digital silence, want none", len(tracks[0].Samples))
	}

	// The versions moved with the behaviour: results cached before the switch
	// (computed from proxy audio) must not serve as this analyzer's answer.
	if (AudioAnalyzer{}).Version() < 2 || (AudioOnsetAnalyzer{}).Version() < 2 || (RustAudioAnalyzer{}).Version() < 2 {
		t.Error("the audio analyzers changed what they decode without a version bump — stale proxy-audio cache entries would survive")
	}
}

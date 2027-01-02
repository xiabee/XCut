package render

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiabee/XCut/internal/timeline"
	"github.com/xiabee/XCut/internal/xcerr"
)

func countProbeLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

// TestSourceProbesKeepsOneAnswerPerPath pins the memo itself: repeated calls
// for one path cost one ffprobe, a second path is probed on its own, and the
// two answers stay per-path (the shim's "silent" rule makes them differ).
func TestSourceProbesKeepsOneAnswerPerPath(t *testing.T) {
	tools := requireTools(t)
	dir := t.TempDir()
	logPath := filepath.Join(dir, "probe.log")
	tools.FFprobe = os.Args[0]
	t.Setenv("XCUT_FAKE_FFPROBE_LOG", logPath)

	loud := filepath.Join(dir, "loud.mp4")
	silent := filepath.Join(dir, "silent.mp4")
	for _, p := range []string{loud, silent} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	probes := &sourceProbes{}
	for i := 0; i < 3; i++ {
		got, err := probes.hasAudio(context.Background(), tools, loud)
		if err != nil || !got {
			t.Fatalf("loud source call %d: hasAudio=%v err=%v, want true", i, got, err)
		}
	}
	for i := 0; i < 2; i++ {
		got, err := probes.hasAudio(context.Background(), tools, silent)
		if err != nil || got {
			t.Fatalf("silent source call %d: hasAudio=%v err=%v, want false", i, got, err)
		}
	}
	if got := countProbeLines(t, logPath); got != 2 {
		t.Fatalf("ffprobe ran %d times for 2 sources queried 5 times; want 2", got)
	}
}

// TestNormalizeClipsProbesEachSourceOnce is the end-to-end guard: six clips
// cut from two sources pay two ffprobe spawns, not six, on the parallel pool
// and on the serial path alike. Probing per clip used to put one ffprobe spawn
// per clip through the process limiter beside the encoders.
func TestNormalizeClipsProbesEachSourceOnce(t *testing.T) {
	tools := requireTools(t)
	src := fixture(t)
	other := fixture(t)
	tl := fourClipTimeline(src)
	clips := append([]timeline.Clip{}, tl.Tracks[0].Clips...)
	for i := 0; i < 2; i++ {
		clips = append(clips, timeline.Clip{
			ID: fmt.Sprintf("o%d", i+1), AssetID: "b", SourcePath: other,
			SourceStart: float64(i), SourceEnd: float64(i) + 2, TimelineStart: float64(8 + i*2),
			Speed: 1, Volume: 1,
		})
	}
	fades := fadePlan(clips)

	for _, workers := range []int{1, 4} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "probe.log")
			tools.FFprobe = os.Args[0]
			t.Setenv("XCUT_FAKE_FFPROBE_LOG", logPath)

			parts := make([]string, len(clips))
			err := normalizeClips(context.Background(), tl, clips, fades, parts, Options{
				Tools: tools, TempDir: t.TempDir(), ClipWorkers: workers,
				OnProgress: func(int, int) {},
			})
			if err != nil {
				t.Fatal(err)
			}
			for i, p := range parts {
				if _, err := os.Stat(p); err != nil {
					t.Fatalf("normalized part %d missing: %v", i, err)
				}
			}
			if got := countProbeLines(t, logPath); got != 2 {
				t.Fatalf("ffprobe ran %d times for %d clips over 2 sources; want one probe per source (2)", got, len(clips))
			}
		})
	}
}

// TestProbeFailureIsNamedAndShared: a broken source still fails the render
// naming the clip, and does so after a single probe — the failure is shared
// with the clips waiting on the same path rather than re-spawned per clip.
func TestProbeFailureIsNamedAndShared(t *testing.T) {
	tools := requireTools(t)
	src := fixture(t)
	tools.FFprobe = os.Args[0]
	logPath := filepath.Join(t.TempDir(), "probe.log")
	t.Setenv("XCUT_FAKE_FFPROBE_LOG", logPath)
	t.Setenv("XCUT_FAKE_FFPROBE_FAIL", "1")

	tl := fourClipTimeline(src)
	clips := tl.Tracks[0].Clips
	parts := make([]string, len(clips))
	opts := Options{Tools: tools, TempDir: t.TempDir(), ClipWorkers: 4, OnProgress: func(int, int) {}}
	fades := fadePlan(clips)
	done := make(chan error, 1)
	go func() {
		done <- normalizeClips(context.Background(), tl, clips, fades, parts, opts)
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(2 * time.Minute):
		t.Fatal("normalizeClips did not return after a refusing ffprobe")
	}
	if err == nil {
		t.Fatal("a refusing ffprobe must fail the render")
	}
	if code := xcerr.CodeOf(err); code != xcerr.CodeRenderFailure {
		t.Fatalf("error code = %s, want render failure", code)
	}
	if !strings.Contains(err.Error(), "cannot probe source for clip") {
		t.Fatalf("error must name the clip it was probing: %v", err)
	}
	if got := countProbeLines(t, logPath); got != 1 {
		t.Fatalf("ffprobe ran %d times for a failing source shared by %d clips; want 1", got, len(clips))
	}
}

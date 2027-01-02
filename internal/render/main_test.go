package render

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestMain doubles as a stand-in FFmpeg when XCUT_FAKE_FFMPEG is set: the render
// package's own binary is then the child process, which is how the rest of this
// repository drives a failing external tool without a shell script or a
// platform-specific stub (see internal/media/limit_test.go).
//
// It has to be TestMain because the real caller decides the argument list — the
// child is invoked as `<this binary> -y -i …`, which the testing flag parser
// would reject before any test ran.
func TestMain(m *testing.M) {
	// XCUT_FAKE_FFPROBE_LOG turns this binary into a recording ffprobe: each
	// invocation appends its argv to the named file and answers the probe JSON
	// ProbeFile parses. A path containing "silent" reports no audio stream, so
	// one shim can serve two sources with different answers. XCUT_FAKE_FFPROBE_FAIL
	// makes the child fail instead. The child side is the only place a probe
	// count is observable without adding a production seam.
	if logPath := os.Getenv("XCUT_FAKE_FFPROBE_LOG"); logPath != "" {
		if f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintln(f, strings.Join(os.Args[1:], " "))
			f.Close()
		}
		if os.Getenv("XCUT_FAKE_FFPROBE_FAIL") == "1" {
			fmt.Fprintln(os.Stderr, "fake ffprobe: refused")
			os.Exit(1)
		}
		audio := `,{"codec_type":"audio","codec_name":"aac","sample_rate":"48000","channels":2}`
		if strings.Contains(os.Args[len(os.Args)-1], "silent") {
			audio = ""
		}
		fmt.Printf(`{"format":{"duration":"10","format_name":"mov,mp4"},"streams":[`+
			`{"codec_type":"video","codec_name":"h264","width":320,"height":240,"duration":"10"}%s]}`, audio)
		os.Exit(0)
	}
	if os.Getenv("XCUT_FAKE_FFMPEG") == "1" {
		// A test that wants the command line, not the failure, names a file for
		// it: the arguments the product assembled are the thing under test, and
		// reading them back from the child is the only way to see them without
		// handing production a seam.
		if p := os.Getenv("XCUT_FAKE_FFMPEG_ARGV"); p != "" {
			if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				fmt.Fprintln(f, strings.Join(os.Args[1:], " "))
				f.Close()
			}
		}
		// XCUT_FAKE_FFMPEG_CREATE names a file the child creates before
		// failing: the "died mid-encode with the output already opened"
		// case whose litter the cleanup arms must answer for.
		if p := os.Getenv("XCUT_FAKE_FFMPEG_CREATE"); p != "" {
			_ = os.WriteFile(p, []byte("partial bytes"), 0o644)
		}
		var flood strings.Builder
		flood.WriteString("START-MARKER ")
		for flood.Len() < 3000 {
			fmt.Fprint(&flood, "diagnostic noise ")
		}
		flood.WriteString(" END-MARKER")
		fmt.Fprint(os.Stderr, flood.String())
		os.Exit(1)
	}
	// A bare exec with no fake-ffmpeg env is an orphaned child: a test let a
	// render outlive itself, so the product execed this binary after t.Setenv
	// had restored the environment. Running the suite from here would mean
	// re-executing every test in a process nobody waits on — an immortal
	// child holding the binary's image lock (go: unlinkat ... Access is
	// denied). The fake ffmpeg is always invoked with the encoder's argument
	// list, and go test always passes -test.* flags, so a bare argv can only
	// be an orphaned exec; refuse it loudly instead.
	if len(os.Args) <= 1 {
		fmt.Fprintln(os.Stderr, "orphaned test child: execed bare without XCUT_FAKE_FFMPEG set — a test let its render outlive itself")
		os.Exit(2)
	}
	os.Exit(m.Run())
}

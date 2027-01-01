package setup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xiabee/XCut/internal/xcerr"
)

// TestPlatformPinMatrix pins which platforms the one-click installer covers
// and which are told to use a package manager, so widening the support surface
// is a visible code change rather than an accident of a map lookup.
func TestPlatformPinMatrix(t *testing.T) {
	cases := []struct {
		goos, goarch string
		wantContains string
		wantOK       bool
	}{
		{"windows", "amd64", "ffmpeg-9.0.1-essentials_build.zip", true},
		{"linux", "amd64", "linux64-gpl", true},
		{"linux", "arm64", "linuxarm64-gpl", true},
		{"linux", "riscv64", "", false},
		{"windows", "arm64", "", false},
		{"darwin", "arm64", "", false},
	}
	for _, c := range cases {
		p, ok := PlatformPin(c.goos, c.goarch)
		if ok != c.wantOK {
			t.Errorf("PlatformPin(%s,%s) ok=%v, want %v", c.goos, c.goarch, ok, c.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if !strings.Contains(p.URL, c.wantContains) {
			t.Errorf("PlatformPin(%s,%s) URL = %q, want it to contain %q", c.goos, c.goarch, p.URL, c.wantContains)
		}
		if len(p.SHA256) != 64 || p.Bytes <= 0 {
			t.Errorf("PlatformPin(%s,%s) is not a complete pin: %+v", c.goos, c.goarch, p)
		}
		if archiveKindFor(p.URL) == archiveUnknown {
			t.Errorf("PlatformPin(%s,%s) URL %q names no extractor", c.goos, c.goarch, p.URL)
		}
	}
	if got, ok := PlatformPin("windows", "amd64"); !ok || got != FFmpegPin {
		t.Errorf("windows/amd64 must resolve to FFmpegPin, got %+v ok=%v", got, ok)
	}
}

// TestLinuxPinsMatchTheFetchScript keeps the product pin and the gate pin on
// the same artifact: scripts/fetch-stock-ffmpeg.sh is what the Kylin quality
// gate downloads for its test suite, and an installer that fetched a different
// build would make the product run something the gate never tested. Bumping
// one pin without the other fails here.
func TestLinuxPinsMatchTheFetchScript(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "scripts", "fetch-stock-ffmpeg.sh"))
	if err != nil {
		t.Fatalf("cannot read the stock FFmpeg pin script: %v", err)
	}
	script := string(b)
	for arch, pin := range LinuxFFmpegPins {
		if !strings.Contains(script, pin.SHA256) {
			t.Errorf("linux/%s pin SHA256 %s is not in scripts/fetch-stock-ffmpeg.sh — bump both", arch, pin.SHA256)
		}
		if !strings.Contains(script, path.Base(pin.URL)) {
			t.Errorf("linux/%s pin file %s is not in scripts/fetch-stock-ffmpeg.sh — bump both", arch, path.Base(pin.URL))
		}
		if !strings.Contains(script, strconv.FormatInt(pin.Bytes, 10)) {
			t.Errorf("linux/%s pin size %d is not in scripts/fetch-stock-ffmpeg.sh — bump both", arch, pin.Bytes)
		}
	}
}

func TestArchiveKindFromThePinURL(t *testing.T) {
	cases := []struct {
		url  string
		want archiveKind
	}{
		{"https://example.invalid/ffmpeg.zip", archiveZip},
		{"https://example.invalid/ffmpeg.tar.xz", archiveTarXZ},
		{"https://example.invalid/ffmpeg.tar", archiveTar},
		{"https://example.invalid/ffmpeg.7z", archiveUnknown},
		{"https://example.invalid/ffmpeg.tar.gz", archiveUnknown},
		{"https://example.invalid/", archiveUnknown},
	}
	for _, c := range cases {
		if got := archiveKindFor(c.url); got != c.want {
			t.Errorf("archiveKindFor(%q) = %v, want %v", c.url, got, c.want)
		}
	}
	for rawURL, want := range map[string]string{
		"https://example.invalid/ffmpeg.zip":    "zip",
		"https://example.invalid/ffmpeg.tar.xz": "tar.xz",
		"https://example.invalid/ffmpeg.tar":    "tar",
	} {
		if got := archiveSuffix(rawURL); got != want {
			t.Errorf("archiveSuffix(%q) = %q, want %q", rawURL, got, want)
		}
	}
}

// tarBytes builds a tarball whose entries mimic the pinned Linux builds:
// one top-level directory holding bin/ffmpeg and bin/ffprobe, plus whatever
// extra entries a case wants (ffplay, docs, escape attempts).
func tarBytes(t *testing.T, entries []string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, ent := range entries {
		body := []byte("payload-of-" + ent)
		hdr := &tar.Header{Name: ent, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// requireGNUTar gates the tests that actually run tar. The Linux installer's
// production path shells out to GNU tar (Kylin V10 ships 1.30); hosts without
// one skip here and the Linux gate runs the leg instead.
func requireGNUTar(t *testing.T) {
	t.Helper()
	out, err := exec.Command("tar", "--version").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "GNU tar") {
		t.Skipf("GNU tar is not on PATH (%v: %.80s) — the tar leg runs on the Linux gate", err, out)
	}
}

func TestExtractTarToolsPullsOnlyTheTwoTools(t *testing.T) {
	requireGNUTar(t)
	root := t.TempDir()
	archive := filepath.Join(root, "ffmpeg-pinned.tar")
	payload := tarBytes(t, []string{
		"ffmpeg-linux/bin/ffmpeg",
		"ffmpeg-linux/bin/ffprobe",
		"ffmpeg-linux/bin/ffplay", // shipped by the vendor, never extracted
		"ffmpeg-linux/README.txt",
		"../escapes.txt", // not named on the tar command line, never written
	})
	if err := os.WriteFile(archive, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "bin")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}

	ffmpeg, ffprobe, err := extractTarTools(archive, target, "ffmpeg-linux", false)
	if err != nil {
		t.Fatalf("extractTarTools refused the pinned Linux layout: %v", err)
	}
	if ffmpeg != filepath.Join(target, "ffmpeg") || ffprobe != filepath.Join(target, "ffprobe") {
		t.Errorf("extracted to %q / %q, want the two tools under the target root", ffmpeg, ffprobe)
	}
	for path0, want := range map[string]string{
		ffmpeg:  "payload-of-ffmpeg-linux/bin/ffmpeg",
		ffprobe: "payload-of-ffmpeg-linux/bin/ffprobe",
	} {
		b, rerr := os.ReadFile(path0)
		if rerr != nil {
			t.Fatalf("cannot read %s: %v", filepath.Base(path0), rerr)
		}
		if string(b) != want {
			t.Errorf("%s holds %q, want %q", filepath.Base(path0), b, want)
		}
		if runtime.GOOS != "windows" {
			fi, serr := os.Stat(path0)
			if serr != nil || fi.Mode().Perm()&0o111 == 0 {
				t.Errorf("%s is not executable (%v): %v", filepath.Base(path0), fi.Mode(), serr)
			}
		}
	}
	// The directory listing is the observable: no ffplay, no README, no partials.
	if entries, rerr := os.ReadDir(target); rerr != nil {
		t.Fatal(rerr)
	} else if len(entries) != 2 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("install directory holds %v, want exactly ffmpeg and ffprobe", names)
	}
	if _, serr := os.Stat(filepath.Join(root, "escapes.txt")); !os.IsNotExist(serr) {
		t.Fatal("an unnamed archive entry landed outside the selected members")
	}
	if leftover, _ := filepath.Glob(filepath.Join(root, "extract-*")); len(leftover) != 0 {
		t.Errorf("staging directories left behind: %v", leftover)
	}
}

func TestExtractTarToolsRefusesMissingTool(t *testing.T) {
	requireGNUTar(t)
	root := t.TempDir()
	target := filepath.Join(root, "bin")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}

	// Only ffmpeg present: extraction must fail and leave the target empty.
	partial := filepath.Join(root, "partial.tar")
	if err := os.WriteFile(partial, tarBytes(t, []string{"ffmpeg-x/bin/ffmpeg"}), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractTarTools(partial, target, "ffmpeg-x", false); err == nil {
		t.Fatal("a tarball without ffprobe must be refused")
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Fatalf("a failed extraction left files in the target: %v", entries)
	}

	// Wrong root directory: the member names do not exist, so nothing lands.
	full := filepath.Join(root, "full.tar")
	if err := os.WriteFile(full, tarBytes(t, []string{
		"ffmpeg-x/bin/ffmpeg", "ffmpeg-x/bin/ffprobe",
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractTarTools(full, target, "some-other-root", false); err == nil {
		t.Fatal("a tarball whose root does not match the pin must be refused")
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Fatalf("a failed extraction left files in the target: %v", entries)
	}
}

// TestExtractTarXZWhenXzIsAvailable drives the real .tar.xz path through
// extractArchive: xz compression of a Go-built tar, then the pinned URL suffix
// selecting the -xJf extractor. Kylin has xz (the Linux production path);
// hosts without it skip — the suffix-to-extractor mapping is already pinned by
// TestArchiveKindFromThePinURL.
func TestExtractTarXZWhenXzIsAvailable(t *testing.T) {
	requireGNUTar(t)
	xzBin, err := exec.LookPath("xz")
	if err != nil {
		t.Skip("xz is not on PATH — the .tar.xz leg runs on the Linux gate node")
	}
	root := t.TempDir()
	tarPath := filepath.Join(root, "plain.tar")
	if err := os.WriteFile(tarPath, tarBytes(t, []string{
		"ffmpeg-xz/bin/ffmpeg",
		"ffmpeg-xz/bin/ffprobe",
		"ffmpeg-xz/bin/ffplay",
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	compressed, err := exec.CommandContext(ctx, xzBin, "-c", tarPath).Output()
	if err != nil {
		t.Fatalf("xz -c failed: %v", err)
	}
	xzPath := filepath.Join(root, "ffmpeg-xz.tar.xz")
	if err := os.WriteFile(xzPath, compressed, 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "out")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	ffmpeg, ffprobe, err := extractArchive(Pin{URL: "https://fake.local/ffmpeg-xz.tar.xz"}, xzPath, target)
	if err != nil {
		t.Fatalf("extractArchive(.tar.xz): %v", err)
	}
	if filepath.Base(ffmpeg) != "ffmpeg" || filepath.Base(ffprobe) != "ffprobe" {
		t.Fatalf("extracted %q / %q, want ffmpeg and ffprobe", ffmpeg, ffprobe)
	}
	b, err := os.ReadFile(ffmpeg)
	if err != nil || string(b) != "payload-of-ffmpeg-xz/bin/ffmpeg" {
		t.Errorf("extracted ffmpeg holds %q (%v), want the archive's own bytes", b, err)
	}
	if entries, _ := os.ReadDir(target); len(entries) != 2 {
		t.Errorf("install directory holds %d entries, want exactly 2", len(entries))
	}
}

// TestInstallTarArchiveHappyPath is the Linux twin of TestInstallHappyPath:
// an Installer pinned to a .tar artifact must land ffmpeg/ffprobe (no .exe),
// leave ffplay alone and remove the scratch archive before reporting done.
func TestInstallTarArchiveHappyPath(t *testing.T) {
	requireSupportedPlatform(t)
	requireGNUTar(t)
	root := t.TempDir()
	payload := tarBytes(t, []string{
		"ffmpeg-x/bin/ffmpeg",
		"ffmpeg-x/bin/ffprobe",
		"ffmpeg-x/bin/ffplay",
		"ffmpeg-x/README.txt",
	})
	sum := sha256.Sum256(payload)
	in := &Installer{
		TargetDir:  filepath.Join(root, "bin"),
		ScratchDir: filepath.Join(root, "scratch"),
		Fetch:      fakeFetch(payload),
		Verify:     func(string, string) error { return nil },
		Artifact:   Pin{URL: "https://fake.local/ffmpeg-x.tar", SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(payload))},
		GOOS:       "linux",
		GOARCH:     "amd64",
	}
	if err := in.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := waitPhase(t, in, PhaseDone)
	if st.FFmpegPath != filepath.Join(root, "bin", "ffmpeg") || st.FFprobePath != filepath.Join(root, "bin", "ffprobe") {
		t.Fatalf("done status names the wrong tools: %+v", st)
	}
	if entries, err := os.ReadDir(filepath.Join(root, "bin")); err != nil {
		t.Fatal(err)
	} else if len(entries) != 2 {
		t.Errorf("bin holds %d entries, want ffmpeg and ffprobe only", len(entries))
	}
	if _, err := os.Stat(filepath.Join(root, "scratch", "ffmpeg-pinned.tar")); !os.IsNotExist(err) {
		t.Fatal("scratch archive must be removed after the install")
	}
	if st.Source != in.Artifact.URL {
		t.Errorf("Status.Source = %q, want the pin's own URL %q", st.Source, in.Artifact.URL)
	}
}

// TestStartRefusesUnknownArchiveFormat: a pin whose URL names no extractor is
// refused before a download starts, and the refusal leaves no phase behind.
func TestStartRefusesUnknownArchiveFormat(t *testing.T) {
	root := t.TempDir()
	in := &Installer{
		TargetDir:  filepath.Join(root, "bin"),
		ScratchDir: filepath.Join(root, "scratch"),
		Artifact:   Pin{URL: "https://fake.local/ffmpeg.7z", SHA256: strings.Repeat("0", 64), Bytes: 1},
		GOOS:       "linux",
		GOARCH:     "amd64",
	}
	err := in.Start(context.Background())
	if err == nil {
		t.Fatal("Start accepted an artifact with no known archive format")
	}
	if code := xcerr.CodeOf(err); code != xcerr.CodeUnsupportedMedia {
		t.Fatalf("refusal code %q, want unsupported_media", code)
	}
	if st := in.Status(); st.Phase != PhaseIdle {
		t.Fatalf("a refused install must not leave a phase behind: %q", st.Phase)
	}
}

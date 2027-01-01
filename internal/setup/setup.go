// Package setup implements the owner-directed component auto-install:
// detect what the environment is missing and install it after telling the
// user what will happen. The only installable component today is FFmpeg,
// fetched from one pinned, hash-checked official source — the core still
// never bundles binaries (the download happens on the user's machine, at
// the user's click, from the URL in plain sight in the UI).
package setup

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/xiabee/XCut/internal/xcerr"
)

// Pin is a pinned artifact identity: URL (displayed to the user), exact
// size (download ceiling) and SHA256 (integrity gate).
type Pin struct {
	URL    string
	SHA256 string
	Bytes  int64
}

// FFmpegPin is the pinned Windows FFmpeg source: Gyan.dev's official
// essentials build, published on GitHub releases (stable per-tag URLs). URL,
// size and SHA256 are pinned here so a compromised mirror or a moved artifact
// fails loudly instead of installing something else. Bumping the pin is a code
// change on purpose.
var FFmpegPin = Pin{
	URL:    "https://github.com/GyanD/codexffmpeg/releases/download/9.0.1/ffmpeg-9.0.1-essentials_build.zip",
	SHA256: "fec81ae03971d9dd4be3ebe02e263bd2ec1d789483f931bdba5f5715e65da2e9",
	Bytes:  111253802,
}

// LinuxFFmpegPins are the pinned stock builds for Linux, per GOARCH: BtbN's
// FFmpeg-Builds GPL tarballs at a **month-end** autobuild tag. They are the
// same artifacts scripts/fetch-stock-ffmpeg.sh fetches for the Kylin gate (the
// vendor FFmpeg on that box cannot drive XCut, D13), and a test keeps the two
// pins in step. The digest is the sha256 the GitHub release API publishes for
// the asset and the one the fetched bytes were verified against on 2027-01-01.
// The tag must be a month-end one: BtbN prunes daily autobuilds (the previous
// pin `autobuild-2026-09-20-13-11` answered 404 by 2027-01-01); month-end
// releases are the ones the upstream keeps.
var LinuxFFmpegPins = map[string]Pin{
	"arm64": {
		URL:    "https://github.com/FFmpeg-Builds/FFmpeg-Builds/releases/download/autobuild-2026-12-31-12-43/ffmpeg-n9.1-70-g8012bd6348-linuxarm64-gpl-9.1.tar.xz",
		SHA256: "90db90eeb38bb8b73bf41649ad4fa115882515e9ae2a7901d6bb6c32da9fdf27",
		Bytes:  54422344,
	},
	"amd64": {
		URL:    "https://github.com/FFmpeg-Builds/FFmpeg-Builds/releases/download/autobuild-2026-12-31-12-43/ffmpeg-n9.1-70-g8012bd6348-linux64-gpl-9.1.tar.xz",
		SHA256: "ccf33a202987e869a76ae369baf12e5d98d4f585086f460f8980ce51e51e9943",
		Bytes:  65142508,
	},
}

// PlatformPin returns the pinned FFmpeg build the installer fetches on a
// platform: windows/amd64 is the Gyan.dev zip, linux/amd64 and linux/arm64 are
// the BtbN tarballs. ok is false where nothing is pinned — Start refuses there
// with the package-manager remedy instead of guessing at an artifact.
func PlatformPin(goos, goarch string) (Pin, bool) {
	if goos == "windows" && goarch == "amd64" {
		return FFmpegPin, true
	}
	if goos == "linux" {
		if p, ok := LinuxFFmpegPins[goarch]; ok {
			return p, true
		}
	}
	return Pin{}, false
}

const (
	fetchTimeout     = 30 * time.Minute
	extractTimeout   = 10 * time.Minute
	verifyTimeout    = 30 * time.Second
	progressInterval = 4 << 20 // report every ~4 MiB
)

// Phase is the installer's coarse lifecycle state (what the UI polls).
type Phase string

const (
	PhaseIdle        Phase = "idle"
	PhaseDownloading Phase = "downloading"
	PhaseExtracting  Phase = "extracting"
	PhaseVerifying   Phase = "verifying"
	PhaseDone        Phase = "done"
	PhaseError       Phase = "error"
)

// Status is the JSON face of the installer state.
type Status struct {
	Phase       Phase     `json:"phase"`
	ProgressPct float64   `json:"progress_pct"`
	Error       string    `json:"error,omitempty"`
	Source      string    `json:"source"`
	SizeBytes   int64     `json:"size_bytes"`
	TargetDir   string    `json:"target_dir"`
	FFmpegPath  string    `json:"ffmpeg_path,omitempty"`
	FFprobePath string    `json:"ffprobe_path,omitempty"`
	StartedAt   time.Time `json:"started_at,omitempty"`
	FinishedAt  time.Time `json:"finished_at,omitempty"`
}

// Fetcher streams the pinned artifact to dst, reporting cumulative bytes.
// The real implementation is fetchPinned, bound to the URL of the pin in force
// (nil Fetch means that one); tests inject fakes.
type Fetcher func(ctx context.Context, dst io.Writer, progress func(fetched int64)) (err error)

// Verifier sanity-checks both installed tools (real: run each with `-version` and
// require it to answer as the tool its path claims to be).
type Verifier func(ffmpegPath, ffprobePath string) error

// Installer installs FFmpeg into TargetDir. All mutable state is guarded
// by mu; Start is single-flight, Status is safe for concurrent polling.
type Installer struct {
	TargetDir  string  // ffmpeg and ffprobe land here (ffmpeg.exe/ffprobe.exe on Windows)
	ScratchDir string  // where the downloaded archive lives (removed when done)
	Fetch      Fetcher // nil: fetch the pin's own URL (the production path)
	Verify     Verifier
	// Artifact is the pinned download identity; zero uses the platform's
	// pinned build (tests override it to describe their fake payload).
	Artifact Pin
	// GOOS/GOARCH override the runtime platform for pin selection (empty
	// means runtime.GOOS/GOARCH). Tests set them to exercise the unsupported
	// platform refusal and the Linux pins on one host; the shipped installer
	// leaves them empty.
	GOOS   string
	GOARCH string
	// Now stubs time for tests; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	st      Status
	running bool
}

// platform reports the target platform whose pin the installer resolves.
func (in *Installer) platform() (string, string) {
	goos, goarch := in.GOOS, in.GOARCH
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	return goos, goarch
}

// pin resolves the effective artifact identity: the explicit Artifact when set
// (tests), else the platform's pinned build. ok is false when nothing is
// pinned for the platform.
func (in *Installer) pin() (Pin, bool) {
	if in.Artifact.URL != "" || in.Artifact.SHA256 != "" || in.Artifact.Bytes != 0 {
		return in.Artifact, true
	}
	goos, goarch := in.platform()
	return PlatformPin(goos, goarch)
}

// NewFFmpegInstaller builds the real installer writing under exeDir
// (config.Resolve's neighborTools and media.ResolveTools both probe
// exeDir/bin for ffmpeg on every platform).
func NewFFmpegInstaller(exeDir, scratchDir string) *Installer {
	return &Installer{
		TargetDir:  filepath.Join(exeDir, "bin"),
		ScratchDir: scratchDir,
		Verify:     verifyTools,
	}
}

// Status snapshots the current state. A never-started installer reports
// idle (the zero value carries no phase).
func (in *Installer) Status() Status {
	in.mu.Lock()
	defer in.mu.Unlock()
	st := in.st
	if st.Phase == "" {
		st.Phase = PhaseIdle
	}
	return st
}

// ErrBusy is returned by Start when an install is already running.
var ErrBusy = errors.New("an FFmpeg install is already running")

// Start begins an install. Single-flight: a second concurrent start is
// ErrBusy (the API maps it to 409). Platforms with no pinned artifact are
// refused honestly with the package-manager remedy. The install outlives the
// HTTP request that triggered it: the context is detached from cancellation
// and bounded by the fetch/extract/verify timeouts.
func (in *Installer) Start(ctx context.Context) error {
	goos, goarch := in.platform()
	if _, ok := PlatformPin(goos, goarch); !ok {
		return xcerr.E(xcerr.CodeUnsupportedMedia,
			fmt.Sprintf("automatic FFmpeg install is not available on %s/%s — install FFmpeg with your package manager and point XCUT_FFMPEG/XCUT_FFPROBE at it", goos, goarch), nil)
	}
	pin, _ := in.pin()
	if archiveKindFor(pin.URL) == archiveUnknown {
		return xcerr.E(xcerr.CodeUnsupportedMedia,
			"the pinned FFmpeg artifact has an unsupported archive format — refusing it", nil)
	}
	in.mu.Lock()
	if in.running {
		in.mu.Unlock()
		return xcerr.E(xcerr.CodeConflict, "an FFmpeg install is already running", ErrBusy)
	}
	in.running = true
	now := in.now()
	in.st = Status{
		Phase:     PhaseDownloading,
		Source:    pin.URL,
		SizeBytes: pin.Bytes,
		TargetDir: in.TargetDir,
		StartedAt: now,
	}
	in.mu.Unlock()
	go in.run(context.WithoutCancel(ctx))
	return nil
}

func (in *Installer) now() time.Time {
	if in.Now != nil {
		return in.Now()
	}
	return time.Now()
}

func (in *Installer) setPhase(p Phase) {
	in.mu.Lock()
	in.st.Phase = p
	in.mu.Unlock()
}

func (in *Installer) setProgress(pct float64) {
	in.mu.Lock()
	in.st.ProgressPct = pct
	in.mu.Unlock()
}

func (in *Installer) fail(err error) {
	in.mu.Lock()
	in.st.Phase = PhaseError
	in.st.Error = err.Error() // user-safe: message strings here are authored, not OS traces
	in.st.FinishedAt = in.now()
	in.running = false
	in.mu.Unlock()
}

func (in *Installer) succeed(ffmpegPath, ffprobePath string) {
	in.mu.Lock()
	in.st.Phase = PhaseDone
	in.st.ProgressPct = 100
	in.st.FFmpegPath = ffmpegPath
	in.st.FFprobePath = ffprobePath
	in.st.FinishedAt = in.now()
	in.running = false
	in.mu.Unlock()
}

func (in *Installer) run(ctx context.Context) {
	if err := in.runErr(ctx); err != nil {
		in.fail(err)
	}
}

func (in *Installer) runErr(ctx context.Context) error {
	if err := os.MkdirAll(in.TargetDir, 0o755); err != nil {
		return xcerr.E(xcerr.CodeInternal, "cannot create the install directory", err)
	}
	// A crashed previous attempt can orphan <tool>.partial beside the
	// target: extractFile names its temp file after the destination, and a
	// kill between create and rename leaves ~100 MB of ffmpeg that no other
	// sweeper covers — the workspace cleanup never looks next to the exe.
	// The scratch zip two steps down already lived by this exact rule.
	if stale, gerr := filepath.Glob(filepath.Join(in.TargetDir, "*.partial")); gerr == nil {
		for _, p := range stale {
			_ = os.Remove(p) // crashed-attempt litter; the fresh extract rewrites whatever it needs
		}
	}
	if in.ScratchDir != "" {
		if err := os.MkdirAll(in.ScratchDir, 0o755); err != nil {
			return xcerr.E(xcerr.CodeInternal, "cannot create the download directory", err)
		}
	}

	// Download to scratch with on-the-fly hashing; the pinned size doubles
	// as a hard ceiling so a hijacked source cannot stream forever.
	pin, _ := in.pin()
	hasher := sha256.New()
	archivePath := filepath.Join(in.ScratchDir, "ffmpeg-pinned."+archiveSuffix(pin.URL))
	_ = os.Remove(archivePath) // a crashed previous attempt may leave one behind
	f, err := os.Create(archivePath)
	if err != nil {
		return xcerr.E(xcerr.CodeInternal, "cannot create the download file", err)
	}
	defer os.Remove(archivePath)
	counter := &countingWriter{w: io.MultiWriter(f, hasher), total: pin.Bytes, last: 0, cb: in.setProgress}
	fetch := in.Fetch
	if fetch == nil {
		// Bound to the URL of the pin the size and hash below are checked
		// against, so the artifact gated is the artifact fetched.
		fetch = func(ctx context.Context, dst io.Writer, progress func(int64)) error {
			return fetchPinned(ctx, pin.URL, dst, progress)
		}
	}
	fetchErr := fetch(ctx, counter, func(int64) {})
	closeErr := f.Close()
	if fetchErr != nil {
		if errors.Is(fetchErr, errOverPin) {
			// The stream ran past the pin and was cut off there: say which
			// ceiling it was, in the user's terms, instead of "failed".
			return xcerr.E(xcerr.CodeResourceLimit,
				fmt.Sprintf("download exceeded the pinned size (%d bytes) — refusing the artifact", pin.Bytes), fetchErr)
		}
		return xcerr.E(xcerr.CodeInternal, "FFmpeg download failed", fetchErr)
	}
	if closeErr != nil {
		return xcerr.E(xcerr.CodeInternal, "cannot save the download", closeErr)
	}
	got := counter.n
	if got != pin.Bytes {
		return xcerr.E(xcerr.CodeResourceLimit,
			fmt.Sprintf("download size mismatch (got %d bytes, want %d) — refusing the artifact", got, pin.Bytes), nil)
	}
	if sum := hex.EncodeToString(hasher.Sum(nil)); sum != pin.SHA256 {
		return xcerr.E(xcerr.CodeResourceLimit,
			"download failed checksum verification — refusing the artifact", nil)
	}

	in.setPhase(PhaseExtracting)
	ffmpegPath, ffprobePath, err := extractArchive(pin, archivePath, in.TargetDir)
	if err != nil {
		return err
	}

	in.setPhase(PhaseVerifying)
	verify := in.Verify
	if verify == nil {
		verify = verifyTools
	}
	if err := verify(ffmpegPath, ffprobePath); err != nil {
		// Which tool failed is in the cause: the two answers differ, and "ffprobe"
		// in this sentence would have been wrong half the time.
		return xcerr.E(xcerr.CodeFFmpegFailure, "the installed FFmpeg tools did not verify", err)
	}
	// Remove the scratch archive *before* publishing success. The deferred
	// cleanup below still covers the error paths, but leaving it to the return
	// meant a client polling status could see phase=done while the zip was
	// still on disk — the UI's "finished, nothing left behind" claim was
	// briefly false, and a test that polls exactly that window caught it.
	if in.ScratchDir != "" {
		_ = os.Remove(archivePath)
	}
	in.succeed(ffmpegPath, ffprobePath)
	return nil
}

// countingWriter counts bytes and reports progress at coarse intervals
// (every write would thrash the mutex the UI polls through).
type countingWriter struct {
	w     io.Writer
	n     int64
	total int64
	last  int64
	cb    func(pct float64)
}

// errOverPin ends a stream that ran past its pinned size; Install maps it to
// the resource-limit refusal that names the ceiling.
var errOverPin = errors.New("download exceeds the pinned size")

func (c *countingWriter) Write(p []byte) (int, error) {
	// The pinned size is a ceiling during the stream, not a verdict after it:
	// a source that keeps sending is cut off at the pin, so a hijacked or
	// looping mirror cannot fill the scratch disk while the hash is still
	// being computed over bytes that were never going to be accepted.
	if c.total > 0 && c.n+int64(len(p)) > c.total {
		room := int(c.total - c.n)
		var n int
		var err error
		if room > 0 {
			n, err = c.w.Write(p[:room])
			c.n += int64(n)
		}
		if err != nil {
			return n, err
		}
		return n, errOverPin
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	if c.n-c.last >= progressInterval {
		c.last = c.n
		c.progress()
	}
	return n, err
}

func (c *countingWriter) progress() {
	if c.cb != nil && c.total > 0 {
		pct := float64(c.n) / float64(c.total) * 100
		if pct > 99 {
			pct = 99 // the last percent belongs to extract+verify
		}
		c.cb(pct)
	}
}

// extractTools pulls exactly ffmpeg.exe and ffprobe.exe out of the archive
// (anything else in the build — docs, previews, ffplay — is not installed).
// Entry names are normalized and escape-checked before any file is created.
func extractTools(zipPath, targetDir string) (ffmpegPath, ffprobePath string, err error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", "", xcerr.E(xcerr.CodeInternal, "cannot open the downloaded archive", err)
	}
	defer zr.Close()

	want := map[string]*string{
		"ffmpeg.exe":  &ffmpegPath,
		"ffprobe.exe": &ffprobePath,
	}
	for _, f := range zr.File {
		if f.Mode().IsDir() {
			continue
		}
		base := filepath.Base(strings.ReplaceAll(f.Name, "\\", "/"))
		dst, isTool := want[base]
		if !isTool || *dst != "" {
			continue // not a tool we install, or a duplicate entry — refuse by skipping
		}
		if !safeZipName(f.Name) {
			return "", "", xcerr.E(xcerr.CodeResourceLimit,
				"archive entry escapes the install directory — refusing the artifact", nil)
		}
		p := filepath.Join(targetDir, base)
		if err := extractFile(f, p); err != nil {
			return "", "", err
		}
		*dst = p
	}
	if ffmpegPath == "" || ffprobePath == "" {
		return "", "", xcerr.E(xcerr.CodeInternal,
			"archive does not contain ffmpeg.exe and ffprobe.exe — refusing the artifact", nil)
	}
	return ffmpegPath, ffprobePath, nil
}

// extractTarTools pulls bin/ffmpeg and bin/ffprobe out of a Linux build
// tarball (root is the archive's top-level directory). tar runs as a direct
// argv child — no shell, no pipeline (AGENTS.md rule 2) — bounded by
// extractTimeout, writing into a fresh staging directory. Only the two member
// paths are named on its command line: the vendor's ffplay, headers and docs
// are never unpacked, and entries outside the named members cannot land. The
// archive was already hash-gated by runErr before this is reached.
func extractTarTools(archivePath, targetDir, root string, xz bool) (ffmpegPath, ffprobePath string, err error) {
	if root == "" || root == "." || root == ".." || strings.ContainsAny(root, "/\\") {
		return "", "", xcerr.E(xcerr.CodeInternal,
			"the pinned archive has no usable top-level directory — refusing the artifact", nil)
	}
	tarBin, lerr := exec.LookPath("tar")
	if lerr != nil {
		return "", "", xcerr.E(xcerr.CodeUnsupportedMedia,
			"unpacking the downloaded archive needs the system tar — install tar and xz, or use your package manager", lerr)
	}
	stage, serr := os.MkdirTemp(filepath.Dir(archivePath), "extract-*")
	if serr != nil {
		return "", "", xcerr.E(xcerr.CodeInternal, "cannot create the extraction directory", serr)
	}
	defer os.RemoveAll(stage)

	flag := "-xf"
	if xz {
		flag = "-xJf"
	}
	members := []string{root + "/bin/ffmpeg", root + "/bin/ffprobe"}
	// tar runs with its working directory set to the staging dir and the
	// archive named relative to it (../<base>): no absolute path or -C argument
	// crosses the child's argument list, so a Windows drive letter can never be
	// mistaken for a remote host by GNU tar (--force-local pins that reading on
	// a POSIX host too, where it is a no-op).
	archiveFromStage := filepath.ToSlash(filepath.Join("..", filepath.Base(archivePath)))
	args := append([]string{"--force-local", flag, archiveFromStage, "--no-same-owner", "--no-same-permissions", "--"}, members...)
	ctx, cancel := context.WithTimeout(context.Background(), extractTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, tarBin, args...)
	cmd.Dir = stage
	out, rerr := cmd.CombinedOutput()
	if rerr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", "", xcerr.E(xcerr.CodeResourceLimit,
				"unpacking the downloaded archive took too long — giving up", rerr)
		}
		return "", "", xcerr.E(xcerr.CodeInternal,
			"cannot unpack the downloaded archive", fmt.Errorf("%w: %s", rerr, trimOutput(out)))
	}

	ffmpegPath = filepath.Join(targetDir, "ffmpeg")
	ffprobePath = filepath.Join(targetDir, "ffprobe")
	for _, tool := range []struct {
		staged string
		dst    string
	}{
		{filepath.Join(stage, filepath.FromSlash(members[0])), ffmpegPath},
		{filepath.Join(stage, filepath.FromSlash(members[1])), ffprobePath},
	} {
		if fi, terr := os.Stat(tool.staged); terr != nil || fi.IsDir() {
			return "", "", xcerr.E(xcerr.CodeInternal,
				"archive does not contain ffmpeg and ffprobe — refusing the artifact", nil)
		}
		if cerr := installTool(tool.staged, tool.dst); cerr != nil {
			return "", "", cerr
		}
	}
	return ffmpegPath, ffprobePath, nil
}

// installTool copies a staged tool into the target directory with the same
// crash-safe discipline extractFile uses: write beside the destination as
// .partial, set the executable bit explicitly (tar just ran with
// --no-same-permissions, so the mode must not depend on the archive's), then
// rename into place.
func installTool(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return xcerr.E(xcerr.CodeInternal, "cannot read the unpacked tool", err)
	}
	defer in.Close()
	tmp := dst + ".partial"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return xcerr.E(xcerr.CodeInternal, "cannot write the install file", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return xcerr.E(xcerr.CodeInternal, "cannot copy the unpacked tool", err)
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return xcerr.E(xcerr.CodeInternal, "cannot save the install file", err)
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return xcerr.E(xcerr.CodeInternal, "cannot mark the install file executable", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return xcerr.E(xcerr.CodeInternal, "cannot finalize the install file", err)
	}
	return nil
}

// archiveKind is the packaging a pinned artifact URL declares. The format is
// decided from the pin's filename, never sniffed from downloaded bytes: the
// extractor is chosen before anything is unpacked, and an unknown shape is
// refused up front.
type archiveKind int

const (
	archiveUnknown archiveKind = iota
	archiveZip
	archiveTar
	archiveTarXZ
)

func archiveKindFor(rawURL string) archiveKind {
	base := path.Base(rawURL)
	switch {
	case strings.HasSuffix(base, ".zip"):
		return archiveZip
	case strings.HasSuffix(base, ".tar.xz"):
		return archiveTarXZ
	case strings.HasSuffix(base, ".tar"):
		return archiveTar
	}
	return archiveUnknown
}

// archiveSuffix names the scratch download after the pin's own packaging.
func archiveSuffix(rawURL string) string {
	base := path.Base(rawURL)
	switch {
	case strings.HasSuffix(base, ".tar.xz"):
		return "tar.xz"
	case strings.HasSuffix(base, ".tar"):
		return "tar"
	case strings.HasSuffix(base, ".zip"):
		return "zip"
	}
	return "archive"
}

// extractArchive unpacks exactly the two tools a pinned archive carries, by
// the packaging its URL names: the Windows zip (ffmpeg.exe/ffprobe.exe) or the
// Linux tarball (ffmpeg/ffprobe).
func extractArchive(pin Pin, archivePath, targetDir string) (ffmpegPath, ffprobePath string, err error) {
	base := path.Base(pin.URL)
	switch archiveKindFor(pin.URL) {
	case archiveZip:
		return extractTools(archivePath, targetDir)
	case archiveTar:
		return extractTarTools(archivePath, targetDir, strings.TrimSuffix(base, ".tar"), false)
	case archiveTarXZ:
		return extractTarTools(archivePath, targetDir, strings.TrimSuffix(base, ".tar.xz"), true)
	default:
		return "", "", xcerr.E(xcerr.CodeUnsupportedMedia,
			"the pinned FFmpeg artifact has an unsupported archive format — refusing it", nil)
	}
}

// safeZipName is the zip-slip guard: every installed entry must be a plain
// relative path. Windows archives use "/" separators; backslashes, parent
// segments, absolute paths and drive prefixes all refuse.
func safeZipName(name string) bool {
	if name == "" || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") {
		return false
	}
	if filepath.IsAbs(name) || strings.Contains(name, "..") || filepath.VolumeName(name) != "" {
		return false
	}
	return true
}

func extractFile(f *zip.File, dst string) error {
	src, err := f.Open()
	if err != nil {
		return xcerr.E(xcerr.CodeInternal, "cannot read archive entry", err)
	}
	defer src.Close()
	tmp := dst + ".partial"
	out, err := os.Create(tmp)
	if err != nil {
		return xcerr.E(xcerr.CodeInternal, "cannot write the install file", err)
	}
	if _, err := io.Copy(out, src); err != nil {
		out.Close()
		os.Remove(tmp)
		return xcerr.E(xcerr.CodeInternal, "cannot copy the archive entry", err)
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return xcerr.E(xcerr.CodeInternal, "cannot save the install file", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return xcerr.E(xcerr.CodeInternal, "cannot finalize the install file", err)
	}
	return nil
}

// fetchPinned streams one artifact with a hard timeout, from the URL it is given —
// which is the URL of the pin the install is gated against, never a second source of
// truth. `Status.Source` already reports that URL to the UI, so a fetch that reached for
// the package-level pin instead would tell the user about a download it did not make.
// The size ceiling and hash gate live in runErr (they compare against the pin, not the
// transport), so this is a plain bounded GET.
func fetchPinned(ctx context.Context, url string, dst io.Writer, progress func(fetched int64)) error {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return xcerr.E(xcerr.CodeInternal,
			fmt.Sprintf("download source answered %d", resp.StatusCode), nil)
	}
	n, err := io.Copy(dst, resp.Body)
	if err != nil {
		return err
	}
	if progress != nil {
		progress(n)
	}
	return nil
}

// verifyTools asks both installed binaries what they are. ffprobe alone was not
// enough: extractTools writes two files, the renderer execs the other one on every
// render, and a check that only ever asked ffprobe would publish an unverified
// ffmpeg.exe as an installed tool.
func verifyTools(ffmpegPath, ffprobePath string) error {
	for _, tool := range []struct {
		name string
		path string
	}{
		{"ffmpeg", ffmpegPath},
		{"ffprobe", ffprobePath},
	} {
		if err := verifyTool(tool.path, tool.name); err != nil {
			return err
		}
	}
	return nil
}

// verifyTool runs one installed binary and requires the answer to name it.
func verifyTool(toolPath, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), verifyTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, toolPath, "-version").CombinedOutput()
	if err != nil {
		return xcerr.E(xcerr.CodeFFmpegFailure,
			name+" did not run: "+string(trimOutput(out)), err)
	}
	if !strings.Contains(strings.ToLower(string(trimOutput(out))), name+" version") {
		return xcerr.E(xcerr.CodeFFmpegFailure,
			name+" did not identify itself as "+name+": "+string(trimOutput(out)), nil)
	}
	return nil
}

func trimOutput(b []byte) []byte {
	if len(b) > 400 {
		return b[:400]
	}
	return b
}

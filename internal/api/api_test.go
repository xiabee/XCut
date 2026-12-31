package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xiabee/XCut/internal/config"
	"github.com/xiabee/XCut/internal/pipeline"
	"github.com/xiabee/XCut/internal/storage"
	"github.com/xiabee/XCut/internal/workspace"
	"github.com/xiabee/XCut/internal/xcerr"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	root := t.TempDir()
	db, err := storage.Open(root + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	// Close runs first (cleanups are LIFO) and its failure is logged, not
	// swallowed: the one shuffle strike this suite has taken failed later in
	// TempDir RemoveAll with "t.db: being used by another process" (seed
	// 1790617374610972100, 2026-09-29, not reproducible on the same seed) —
	// the holder was never named because the close result was discarded.
	// A close error here is the lead the next strike needs.
	t.Cleanup(func() {
		if cerr := db.Close(); cerr != nil {
			t.Logf("test db close failed (TempDir removal will name what it held): %v", cerr)
		}
	})

	cfg := config.Default()
	cfg.Workspace = root
	if err := config.Resolve(cfg); err != nil {
		t.Fatal(err)
	}
	ws := workspace.New(root)
	if err := ws.Ensure(); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := &Server{
		DB:   db,
		Pipe: pipeline.NewDeps(context.Background(), db, ws, cfg, logger),
	}
	srv.Pipe.TimelineWriteLock = &srv.TimelineMu
	// The safety net under testing's TempDir cleanup: a job still writing into
	// this server's workspace when the test returns makes RemoveAll fail with
	// "The directory is not empty" — and the child render an export tap queues
	// outlives the export job the test awaited (the win-devops gate's
	// TestExportReusesCaptionsThatAlreadyFit strike, 2027-01-01: 855 passed,
	// 12 skipped, the struck test green on its isolated retry). Cancel every
	// job still queued or running and wait until the rows are terminal: a test
	// that forgot its own awaitQuiet is stopped here by name instead of
	// flaking whichever gate is slowest today.
	t.Cleanup(func() { stopActiveJobs(t, srv) })
	return srv
}

// stopActiveJobs cancels and drains every job this server's queue is running,
// failing the test by name if one refuses to stop — the failure a TempDir
// cleanup would otherwise report as a nameless unlink error. A queued/running
// row the queue holds no cancel handle for was seeded as a fixture (a test
// writing a row by hand to collide with it) and has no goroutine to wait on;
// only the jobs Cancel actually reached are waited for.
func stopActiveJobs(t *testing.T, s *Server) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(30 * time.Second)
	for {
		jobs, err := s.DB.ListJobs(ctx, "")
		if err != nil {
			t.Errorf("test cleanup could not list jobs: %v", err)
			return
		}
		live := 0
		for _, j := range jobs {
			if (j.Status == "queued" || j.Status == "running") && s.Pipe.Queue.Cancel(j.ID) {
				live++
			}
		}
		if live == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("test ended with %d job(s) still active after 30s of cancellation — the TempDir cleanup would race their writes", live)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func do(t *testing.T, s *Server, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	// httptest.NewRequest defaults RemoteAddr to a TEST-NET address, which the
	// authentication gate reads as a remote peer. These tests exercise the
	// routes, not the gate: they are the local client. Gate behavior over a
	// remote peer is TestAuthGate* in auth_test.go.
	req.RemoteAddr = "127.0.0.1:52000"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestHealth(t *testing.T) {
	s := testServer(t)
	rec, out := do(t, s, "GET", "/api/v1/health", "")
	if rec.Code != http.StatusOK || out["ok"] != true {
		t.Fatalf("health: %d %v", rec.Code, out)
	}
	// Toolchain presence drives the UI's setup banner: the field must
	// always be one of the two known states (which one depends on whether
	// the test host has ffmpeg on PATH).
	if ff, ok := out["ffmpeg"].(string); !ok || (ff != "ok" && ff != "missing") {
		t.Fatalf("health ffmpeg state = %v, want ok|missing", out["ffmpeg"])
	}
}

func TestProjectCRUD(t *testing.T) {
	s := testServer(t)

	// Create.
	rec, out := do(t, s, "POST", "/api/v1/projects", `{"name":"e2e"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %v", rec.Code, out)
	}
	p := out["project"].(map[string]any)
	id := p["id"].(string)

	// Duplicate name → 400.
	if rec, _ = do(t, s, "POST", "/api/v1/projects", `{"name":"e2e"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate create: %d", rec.Code)
	}

	// List.
	rec, out = do(t, s, "GET", "/api/v1/projects", "")
	if rec.Code != http.StatusOK || len(out["projects"].([]any)) != 1 {
		t.Fatalf("list: %d %v", rec.Code, out)
	}

	// Get.
	rec, out = do(t, s, "GET", "/api/v1/projects/"+id, "")
	if rec.Code != http.StatusOK || out["project"] == nil {
		t.Fatalf("get: %d", rec.Code)
	}

	// Unknown → 404.
	if rec, _ = do(t, s, "GET", "/api/v1/projects/prj_nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project: %d", rec.Code)
	}

	// Delete then 404.
	if rec, _ = do(t, s, "DELETE", "/api/v1/projects/"+id, ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if rec, _ = do(t, s, "GET", "/api/v1/projects/"+id, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("get after delete: %d", rec.Code)
	}
}

func TestCreateValidation(t *testing.T) {
	s := testServer(t)
	for _, body := range []string{
		`{"name":""}`,
		`{"name":"  "}`,
		`not json`,
		`{"name":"` + strings.Repeat("x", 200) + `"}`,
	} {
		rec, _ := do(t, s, "POST", "/api/v1/projects", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %q: got %d, want 400", body, rec.Code)
		}
	}
}

func TestJobsEndpoints(t *testing.T) {
	s := testServer(t)
	rec, out := do(t, s, "GET", "/api/v1/jobs", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("jobs: %d", rec.Code)
	}
	if _, ok := out["jobs"].([]any); !ok {
		t.Fatalf("jobs not a list: %v", out)
	}
	// Unknown project jobs → 404.
	if rec, _ = do(t, s, "GET", "/api/v1/projects/prj_x/jobs", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project jobs: %d", rec.Code)
	}
}

func TestJobsListLimit(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	prj, err := s.DB.CreateProject(ctx, "bounded")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		j, err := s.DB.CreateJob(ctx, "analyze", prj.ID, "CPU_HEAVY", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.DB.SetJobRunning(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.DB.FinishJob(ctx, j.ID, storage.StatusSucceeded, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	base := "/api/v1/projects/" + prj.ID + "/jobs"
	count := func(path string) int {
		t.Helper()
		rec, out := do(t, s, "GET", path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, rec.Code)
		}
		jobs, ok := out["jobs"].([]any)
		if !ok {
			t.Fatalf("GET %s: jobs is not a list: %v", path, out)
		}
		return len(jobs)
	}
	if n := count(base + "?limit=1"); n != 1 {
		t.Fatalf("limit=1 returned %d finished rows, want 1", n)
	}
	if n := count(base); n != 3 {
		t.Fatalf("default limit returned %d rows, want the 3 that exist", n)
	}
	// limit=0 asks for finished history only in principle — none here.
	if n := count("/api/v1/jobs?limit=0"); n != 0 {
		t.Fatalf("limit=0 returned %d rows, want 0", n)
	}
	// Anything but an integer in range is refused, not quietly clamped.
	for _, q := range []string{"?limit=abc", "?limit=501", "?limit=-1", "?limit=1.5"} {
		for _, path := range []string{base + q, "/api/v1/jobs" + q} {
			if rec, out := do(t, s, "GET", path, ""); rec.Code != http.StatusBadRequest || out["error"] != string(xcerr.CodeValidation) {
				t.Fatalf("GET %s: %d %v, want 400 validation", path, rec.Code, out)
			}
		}
	}
}

func TestErrorCodesDoNotLeakInternals(t *testing.T) {
	s := testServer(t)
	rec, out := do(t, s, "GET", "/api/v1/projects/prj_x", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d", rec.Code)
	}
	e, _ := out["error"].(string)
	if e != string(xcerr.CodeNotFound) {
		t.Fatalf("error code = %v", out)
	}
}

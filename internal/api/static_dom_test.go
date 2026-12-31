package api

import (
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The UI is one HTML file plus script that reaches into it by id. Nothing
// compiles that coupling, so a renamed or deleted element shows up as a
// silently missing control rather than an error — session #13 shipped a
// timeline handle whose pointer target was never drawn, and the empty-state
// editor rendered a panel no code could reach. These tests resolve every id
// the script asks for against the markup that exists, in both files.

var (
	jsDollarIDRe = regexp.MustCompile(`\$\("([a-zA-Z0-9_-]+)"\)`)
	jsQueryIDRe  = regexp.MustCompile(`querySelector(?:All)?\("#([a-zA-Z0-9_-]+)`)
	anyIDRe      = regexp.MustCompile(`id="([a-zA-Z0-9_-]+)"`)
	labelForRe   = regexp.MustCompile(`for="([a-zA-Z0-9_-]+)"`)
	ariaByRe     = regexp.MustCompile(`aria-labelledby="([a-zA-Z0-9_-]+)"`)
	// A class the script switches on: classList.add("x") / remove / toggle.
	jsToggleClassRe = regexp.MustCompile(`classList\.(?:add|remove|toggle)\("([a-zA-Z0-9_-]+)"\)`)
	// Any class selector in the stylesheet, including inside a group
	// (.a, .b {}) and pseudo/state compounds (.open:hover).
	cssClassRe = regexp.MustCompile(`\.([a-zA-Z0-9_-]+)`)
)

// staticFile reads one embedded UI asset.
func staticFile(t *testing.T, name string) string {
	t.Helper()
	b, err := staticFS.ReadFile(name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func definedIDs(t *testing.T) map[string]bool {
	t.Helper()
	ids := map[string]bool{}
	// Elements may also be built by the script itself, so both files count.
	for _, src := range []string{staticFile(t, "static/index.html"), staticFile(t, "static/app.js")} {
		for _, m := range anyIDRe.FindAllStringSubmatch(src, -1) {
			ids[m[1]] = true
		}
	}
	return ids
}

// TestDollarIsGetElementById pins the assumption every other check here makes:
// that $("x") means "the element whose id is x".
func TestDollarIsGetElementById(t *testing.T) {
	js := staticFile(t, "static/app.js")
	if !strings.Contains(js, `const $ = (id) => document.getElementById(id);`) {
		t.Fatal(`$("id") is no longer plain getElementById; update the id-resolution tests to match its real meaning`)
	}
}

// TestSaveRejectionQuotesTheServer: the API distinguishes two 409s (the saved
// document moved under this window / the document sent carries no revision), and the
// distinction dies the moment the UI replaces it with a sentence of its own. The walk
// over the editing surface found the banner asserting "the timeline changed elsewhere"
// for every rejection — a cause the UI cannot check. Pin the failure path to the
// server's words.
func TestSaveRejectionQuotesTheServer(t *testing.T) {
	js := staticFile(t, "static/app.js")
	end := strings.Index(js, "timelineDoc.revision = body.revision;")
	if end < 0 {
		t.Fatal("saveTimeline's success path no longer records the returned revision — find the rejection block above it")
	}
	start := strings.LastIndex(js[:end], "if (!resp.ok) {")
	if start < 0 {
		t.Fatal("no `if (!resp.ok) {` above the success path — the rejection block moved out of saveTimeline")
	}
	// Without this the check would silently fall back to some other function's
	// rejection block if saveTimeline ever lost its own.
	if fn := strings.Index(js, "async function saveTimeline("); fn < 0 || start < fn {
		t.Fatal("the rejection block being checked is not inside saveTimeline")
	}
	path := js[start:end]
	for _, want := range []string{"banner(", "resp.status === 409"} {
		if !strings.Contains(path, want) {
			t.Errorf("the rejection path never reaches %s on screen:\n%s", want, path)
		}
	}
	// The 409 arm's own key literal. Checking `{msg}` anywhere in the block would
	// pass with the conflict text dropped from that arm alone, since the other arm
	// already interpolates it.
	arm := regexp.MustCompile(`(?s)resp\.status === 409\s*\n\s*\?\s*tf\("([^"]*)"`).FindStringSubmatch(path)
	if arm == nil {
		t.Fatalf("the 409 arm is no longer a tf() call with a literal key — read the block above and update this check:\n%s", path)
	}
	if !strings.Contains(arm[1], "{msg}") {
		t.Errorf("the 409 banner writes its own sentence instead of the server's: %s", arm[1])
	}
	if strings.Contains(path, "changed elsewhere") {
		t.Errorf("the UI is back to naming a cause the server did not report:\n%s", path)
	}
}

func TestEveryIDTheScriptReachesForExists(t *testing.T) {
	js := staticFile(t, "static/app.js")
	defined := definedIDs(t)
	var missing []string
	for _, re := range []*regexp.Regexp{jsDollarIDRe, jsQueryIDRe} {
		for _, m := range re.FindAllStringSubmatch(js, -1) {
			if !defined[m[1]] {
				missing = append(missing, m[1])
			}
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("app.js reaches for %d id(s) no markup defines: %s",
			len(missing), strings.Join(dedupe(missing), ", "))
	}
}

// TestLabelAndAriaTargetsExist covers the two attributes that name another
// element: a wrong value there costs the keyboard and screen-reader path,
// which is exactly the path a remote operator uses when the layout is tight.
func TestLabelAndAriaTargetsExist(t *testing.T) {
	html := staticFile(t, "static/index.html")
	defined := definedIDs(t)
	for _, re := range []*regexp.Regexp{labelForRe, ariaByRe} {
		for _, m := range re.FindAllStringSubmatch(html, -1) {
			if !defined[m[1]] {
				t.Errorf("attribute target %q names no element in index.html", m[1])
			}
		}
	}
}

// TestToggledClassesAreStyled closes the other half of the same coupling: the
// script shows and hides things by flipping a class, and nothing compiles the
// claim that the stylesheet answers. It used to flip a class the stylesheet had
// no rule for and, on top of that, left a [hidden] attribute nobody cleared, so
// the project picker's list could never appear and an already-created project
// was unreachable after a reload — while the empty state still read "select or
// create a project". A class no selector reads is not a style miss, it is a
// control that does nothing.
func TestToggledClassesAreStyled(t *testing.T) {
	js := staticFile(t, "static/app.js")
	css := staticFile(t, "static/style.css")

	styled := map[string]bool{}
	for _, m := range cssClassRe.FindAllStringSubmatch(css, -1) {
		styled[m[1]] = true
	}
	if len(styled) == 0 {
		t.Fatal("no class selectors found in style.css — the extractor rotted")
	}

	flipped := map[string]bool{}
	for _, m := range jsToggleClassRe.FindAllStringSubmatch(js, -1) {
		flipped[m[1]] = true
	}
	if len(flipped) == 0 {
		t.Fatal(`no classList.add/remove/toggle("x") calls found in app.js — the extractor rotted`)
	}

	var unstyled []string
	for name := range flipped {
		if !styled[name] {
			unstyled = append(unstyled, name)
		}
	}
	if len(unstyled) > 0 {
		sort.Strings(unstyled)
		t.Errorf("app.js flips %d class(es) no stylesheet rule reads: %s",
			len(unstyled), strings.Join(unstyled, ", "))
	}
}

// TestAriaLabelMatchesItsI18nKey checks the pair written in the markup: an
// element translated through data-i18n-aria must also carry a static
// aria-label, so the field is named even before the script runs.
func TestAriaLabelMatchesItsI18nKey(t *testing.T) {
	html := staticFile(t, "static/index.html")
	for _, tag := range strings.Split(html, "\n") {
		const marker = `data-i18n-aria="`
		i := strings.Index(tag, marker)
		if i < 0 {
			continue
		}
		key := tag[i+len(marker):]
		key = key[:strings.Index(key, `"`)]
		if !strings.Contains(tag, `aria-label="`+key+`"`) {
			t.Errorf("data-i18n-aria=%q has no matching static aria-label in the same tag", key)
		}
	}
}

// TestSignInOutElementsExist pins the remote-access panel specifically: it is
// the only UI a user sees before the session exists, and it is rendered by
// toggling `hidden` on a markup node rather than by the script.
func TestSignInOutElementsExist(t *testing.T) {
	html := staticFile(t, "static/index.html")
	js := staticFile(t, "static/app.js")
	for _, id := range []string{"login-modal", "login-token", "login-error", "login-submit", "sign-out"} {
		if !strings.Contains(html, `id="`+id+`"`) {
			t.Errorf("sign-in flow needs #%s in index.html", id)
		}
		if !strings.Contains(js, `$("`+id+`")`) {
			t.Errorf("index.html has #%s but app.js never resolves it", id)
		}
	}
}

// Every form that carries a submit button must be wired to a submit listener.
// A form without one performs a native submission — the page navigates away,
// UI state is lost, and nothing the user asked for happens. That is not
// hypothetical: the workspace redesign deleted the import-form handler while
// keeping the form, and the path-import button silently reloaded the page for
// three sessions until a real browser drive hit it. Existence of an id (the
// check above) cannot see an unwired form; this can.
// TestTheStripPreviewsTheSaveLayout pins the one-rule contract between the
// editing strip and the save. The strip's blocks are positioned by
// timeline_start, and nothing recompiled that claim: a drag reorder used to
// flip the array while every block kept its stale position, and because
// totalDuration read the new last row's stale timeline_start, the ruler
// collapsed to that clip alone and blew every width up fivefold — the strip
// destroyed by the very gesture that edits it. Every mutation path must run
// the same relayoutClips the save writes, and the save must not keep a
// private copy of the layout arithmetic for them to drift apart again.
func TestTheStripPreviewsTheSaveLayout(t *testing.T) {
	js := staticFile(t, "static/app.js")
	if n := strings.Count(js, "function relayoutClips("); n != 1 {
		t.Fatalf("relayoutClips is defined %d times, want exactly one", n)
	}
	// drop reorder, trim-handle release, inspector Apply, remove/undo remove,
	// undo/redo restore.
	if n := strings.Count(js, "relayoutClips(clipEdits)"); n != 5 {
		t.Errorf("relayoutClips(clipEdits) is called %d times, want 5 (drop, trim release, Apply, remove, undo/redo restore) — an editing path that skips it previews a layout the save will not write", n)
	}
	if n := strings.Count(js, "relayoutClips(kept)"); n != 1 {
		t.Errorf("saveTimeline must derive the document's layout from relayoutClips(kept), found %d call(s)", n)
	}
	// The fits tolerance must live only in xfadeOverlap: a second copy of the
	// comparison is how the strip and the save learned to disagree before.
	if n := strings.Count(js, "playDur(prev) + 1e-9"); n != 1 {
		t.Errorf("the xfade fits-comparison appears %d times, want 1 (inside xfadeOverlap only)", n)
	}
	// totalDuration must be order-independent: the last row of the working
	// copy is wherever the last drag left it, not the reel's end.
	start := strings.Index(js, "function totalDuration(")
	if start < 0 {
		t.Fatal("totalDuration vanished — the ruler and the trim maths both read it")
	}
	body := js[start:]
	if end := strings.Index(body, "\n}"); end >= 0 {
		body = body[:end]
	}
	if strings.Contains(body, "[list.length - 1]") {
		t.Errorf("totalDuration reads the last array row again — a drag reorder collapses the ruler to that row's stale timeline_start:\n%s", body)
	}
}

// TestIdleUITouchesNothingWhenNothingChanged pins the idle-cost rules the UI
// acquired on 2026-12-31. Each one regresses through a one-line edit that
// looks harmless: an asset grid rebuilt on every poll (with a fresh <video>
// and decoder per uncached thumbnail), a job list re-rendered though nothing
// on it changed, polling and health checks in a tab nobody is looking at, a
// whole-strip render per pointermove during a trim drag, and an in-memory
// thumbnail cache with no ceiling. The strings are load-bearing; a refactor
// that renames them re-points the guard in the same change.
func TestIdleUITouchesNothingWhenNothingChanged(t *testing.T) {
	js := staticFile(t, "static/app.js")
	for _, want := range []string{
		// Asset grid: rendered only when the list changed.
		"if (sig !== assetsSig) {",
		"releaseAssetVideos();",
		"function forgetAssetVideo(v)",
		// Job rows: rendered only when something visible changed.
		"if (sig !== jobsSig) {",
		// Assets refresh on a job turning terminal — never on "nothing running".
		"TERMINAL.has(j.status) && !seenTerminal.has(j.id)",
		// The poll asks for a bounded window; the server default is larger.
		"/jobs?limit=20",
		// A hidden tab polls nothing and comes back with an immediate refresh.
		"if (document.hidden) { pollTimer = null; return; }",
		`document.addEventListener("visibilitychange"`,
		"if (!document.hidden) refreshHealth();",
		// Trim drags render once per frame.
		"frame = requestAnimationFrame(() => { frame = null; renderTimeline(); });",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js no longer contains %q", want)
		}
	}
	if strings.Contains(js, "if (!running) refreshAssetsSoon()") {
		t.Error("assets are refreshed on every idle poll again — refresh them when a job turns terminal")
	}
	if strings.Contains(js, "setInterval(refreshHealth, 15000)") {
		t.Error("the health check runs in hidden tabs again")
	}
	// The in-memory thumbnail cache is written only through its bounded path.
	if n := strings.Count(js, "thumbCache.set("); n != 1 {
		t.Errorf("thumbCache.set appears %d times, want exactly once (inside rememberThumb, which caps the map)", n)
	}
	// The trim's move handler must not render outside its animation frame.
	start := strings.Index(js, "const move = (ev) => {")
	if start < 0 {
		t.Fatal("the trim move handler vanished")
	}
	body := js[start:]
	if end := strings.Index(body, "\n    };"); end >= 0 {
		body = body[:end]
	}
	if !strings.Contains(body, "requestAnimationFrame") || strings.Count(body, "renderTimeline()") != 1 {
		t.Errorf("the trim move handler renders per pointer event again:\n%s", body)
	}
	// The per-job watcher ticks nothing while the tab is hidden.
	start = strings.Index(js, "const timer = setInterval(async () => {")
	if start < 0 {
		t.Fatal("watchUntilDone's interval vanished")
	}
	body = js[start:]
	if end := strings.Index(body, "let job;"); end >= 0 {
		body = body[:end]
	}
	if !strings.Contains(body, "if (document.hidden) return;") {
		t.Errorf("watchUntilDone no longer skips hidden ticks:\n%s", body)
	}
}

func TestEverySubmitFormHasAHandler(t *testing.T) {
	html := staticFile(t, "static/index.html")
	js := staticFile(t, "static/app.js")

	formIDRe := regexp.MustCompile(`<form[^>]*id="([a-zA-Z0-9_-]+)"`)
	for _, m := range formIDRe.FindAllStringSubmatch(html, -1) {
		id := m[1]
		wired := strings.Contains(js, `$("`+id+`").addEventListener("submit"`)
		if !wired {
			t.Errorf("form #%s has a submit button in index.html but app.js never listens for its submit event: clicking it would navigate the page away instead of doing the work", id)
		}
	}
}

// TestInspectorInputsStayInsideTheirLabels pins the pairing between a field's
// text and its control in the runtime-built inspector: field() hangs every
// input inside a label, and the xfade-duration input used to be re-parented
// bare onto the inspector box — its label text stayed behind in the grid as
// decoration, so clicking it focused nothing and the input had no accessible
// name for the screen-reader path.
func TestInspectorInputsStayInsideTheirLabels(t *testing.T) {
	js := staticFile(t, "static/app.js")
	if strings.Contains(js, "box.appendChild(tdur)") && !strings.Contains(js, "box.appendChild(tdur.parentElement)") {
		t.Error("the xfade duration input is appended bare to the inspector box — its label is stranded in the grid; append tdur.parentElement instead")
	}
	if !strings.Contains(js, "tdur.parentElement") {
		t.Error("the xfade duration input no longer travels inside its label — inspector fields must reach the DOM with their text attached")
	}
}

// TestThemeTokensCoverBothSchemes: the light block overrides by token NAME,
// so a token added to the dark :root block but missed in [data-theme="light"]
// silently keeps its dark value on a light background — usually unreadable.
// The two blocks must define the same set of custom properties.
func TestThemeTokensCoverBothSchemes(t *testing.T) {
	css := staticFile(t, "static/style.css")
	tokenRe := regexp.MustCompile(`--([a-z0-9-]+):`)
	blockRe := regexp.MustCompile(`(?s)(:root|:root\[data-theme="dark"\]|\[data-theme="light"\]) \{(.*?)\}`)
	dark := map[string]bool{}
	light := map[string]bool{}
	found := 0
	for _, m := range blockRe.FindAllStringSubmatch(css, -1) {
		names := map[string]bool{}
		for _, tk := range tokenRe.FindAllStringSubmatch(m[2], -1) {
			names[tk[1]] = true
		}
		switch m[1] {
		case ":root":
			dark = names
			found++
		case `[data-theme="light"]`:
			light = names
			found++
		}
	}
	if found != 2 || len(dark) == 0 {
		t.Fatalf("theme blocks not found (found=%d, dark tokens=%d) — the extractor or the stylesheet rotted", found, len(dark))
	}
	var missing []string
	for name := range dark {
		if !light[name] {
			missing = append(missing, name)
		}
	}
	for name := range light {
		if !dark[name] {
			missing = append(missing, "+"+name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("the theme token sets drifted (%d token(s)): %s — a token only one scheme defines renders unreadable in the other", len(missing), strings.Join(missing, ", "))
	}
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// TestTheStyleNoteReadsTheDocumentProvenance: the timeline panel's style line
// has one source of truth — the saved document's metadata — and two facts it
// may state: the preset that built the reel, and (only when the key exists)
// the style the export tap's fallback replaced. The reading must not drift to
// some other field the page happens to hold (a picker selection is a wish,
// the document is what happened), and the fallback branch must die if the
// metadata key is renamed on the Go side.
func TestTheStyleNoteReadsTheDocumentProvenance(t *testing.T) {
	html := staticFile(t, "static/index.html")
	js := staticFile(t, "static/app.js")

	if !strings.Contains(html, `id="tl-style"`) {
		t.Fatal("index.html has no tl-style element for the provenance line")
	}
	if !strings.Contains(js, `$("tl-style")`) {
		t.Fatal("app.js never renders the tl-style element")
	}
	// The element the script reaches for must exist (TestEveryIDTheScriptReachesForExists
	// would also catch a rename; this pins the pair directly so a failure here
	// names the provenance line, not "some id"). The reads are checked inside
	// renderStyleNote's own body: the values come from the document's metadata
	// map via the same `md` local every note here uses, and a future edit that
	// moves the read outside the function should fail loudly, not silently.
	start := strings.Index(js, "function renderStyleNote(")
	if start < 0 {
		t.Fatal("app.js has no renderStyleNote function")
	}
	body := js[start:]
	if end := strings.Index(body[1:], "\nfunction "); end >= 0 {
		body = body[:end+1]
	}
	for _, key := range []string{"md.style", "md.style_fallback"} {
		if !strings.Contains(body, key) {
			t.Errorf("renderStyleNote never reads %s — the line would render from something else or nothing", key)
		}
	}
	// Both sentences come from the dictionary: the fallback sentence is the
	// product of the substitution being visible, and its key literal is what
	// ties this panel to the Go-side MetaStyleFallback stamp. The i18n gates
	// (TestI18nKeysCovered / TestI18nPlaceholdersMatch) hold the zh halves.
	for _, key := range []string{
		"reel built by the {style} style",
		"the default style ({from}) cut a degenerate reel — rebuilt with {style}",
	} {
		if !strings.Contains(js, `tf("`+key+`"`) {
			t.Errorf("app.js does not render the provenance sentence %q through tf()", key)
		}
	}
}

// TestTimelineEditsAreDirtyUndoableAndGuarded: the working copy (clipEdits)
// is the user's only copy of a trim until Save succeeds. Before this the page
// could not tell a changed document from a loaded one — Save was enabled on
// every loaded timeline, switching projects dropped edits without a word, and
// a closed tab lost them. The rules pinned here:
//
//   - Save wakes only when the working copy differs from the last loaded or
//     saved document; Reset keeps its own "anything loaded" condition.
//   - Every mutation site records an undo snapshot first, and a drag trim
//     records the snapshot captured before its first pointermove (not the
//     half-trimmed state at pointerup). The count is pinned so a new mutation
//     that forgets rememberUndo fails here rather than silently becoming
//     un-undoable.
//   - A document load (refreshTimeline) clears savedSig and both stacks, then
//     marks the freshly loaded copy as saved.
//   - Ctrl/Cmd+Z undoes, Shift+Ctrl+Z and Ctrl/Cmd+Y redo.
//   - Leaving the page or switching projects with a dirty copy asks first.
func TestTimelineEditsAreDirtyUndoableAndGuarded(t *testing.T) {
	js := staticFile(t, "static/app.js")

	// The dirty test compares the serialized working copy against the last
	// loaded/saved document — not against timelineDoc, which the working copy
	// diverges from as soon as something is edited.
	for _, want := range []string{
		"function clipSig() { return clipEdits ? JSON.stringify(clipEdits) : null; }",
		"function isDirty() { return clipEdits !== null && savedSig !== null && clipSig() !== savedSig; }",
		"function markSaved() { savedSig = clipEdits ? JSON.stringify(clipEdits) : null; }",
		"function resetHistory() { savedSig = null; undoStack = []; redoStack = []; }",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js lost the dirty/history primitive %q", want)
		}
	}

	// Save is disabled for a freshly loaded timeline and enabled once the
	// working copy diverges; Reset stays keyed on "a document is loaded".
	for _, want := range []string{
		`$("btn-tl-save").disabled = !clipEdits || !dirty;`,
		`$("btn-tl-reset").disabled = !clipEdits;`,
		`$("tl-status").textContent = dirty ? t("unsaved changes — Ctrl+Z to undo") : "";`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("renderTimeline no longer states the dirty condition %q — Save, Reset or the status line would lie about unsaved edits", want)
		}
	}

	// Every mutation records the pre-edit snapshot. Count the call sites
	// (definition + five mutations: drop reorder, inspector apply, inspector
	// remove toggle, keyboard remove toggle, trim commit).
	if got := strings.Count(js, "rememberUndo("); got != 6 {
		t.Errorf("app.js has %d rememberUndo( occurrences, want 6 (definition + five mutation sites) — a new mutation must not skip the undo snapshot", got)
	}
	if !strings.Contains(js, "if (undoStack.length > UNDO_LIMIT) undoStack.shift();") {
		t.Error("undoStack is no longer capped at UNDO_LIMIT — long editing sessions would grow it without bound")
	}
	// A drag trims on every pointermove; the snapshot must be the state from
	// before the first move, and only recorded if the drag actually changed
	// the document (a click without movement is not an edit).
	start := strings.Index(js, "function attachTrim(")
	if start < 0 {
		t.Fatal("app.js has no attachTrim function")
	}
	trimBody := sectionFrom(js, start)
	for _, want := range []string{
		"const before = clipSig();",
		"if (clipSig() !== before) rememberUndo(before);",
	} {
		if !strings.Contains(trimBody, want) {
			t.Errorf("attachTrim no longer records a whole-drag undo snapshot (%q missing) — a moved handle would leave a no-op or half-trimmed undo step", want)
		}
	}
	if strings.Index(trimBody, "const before = clipSig();") > strings.Index(trimBody, "const move = (ev) => {") {
		t.Error("attachTrim captures its undo snapshot after the pointermove handler — the snapshot must be taken at pointerdown, before the first trim")
	}

	// Loading a document resets history and marks the copy saved, in that
	// order (a markSaved before clipEdits is assigned would pin the old sig).
	loadStart := strings.Index(js, "async function refreshTimeline()")
	if loadStart < 0 {
		t.Fatal("app.js has no refreshTimeline function")
	}
	loadBody := sectionFrom(js, loadStart)
	resetAt := strings.Index(loadBody, "resetHistory();")
	assignAt := strings.Index(loadBody, "clipEdits = JSON.parse(JSON.stringify(timelineDoc.tracks[0].clips));")
	savedAt := strings.Index(loadBody, "markSaved();")
	if resetAt < 0 || assignAt < 0 || savedAt < 0 {
		t.Fatalf("refreshTimeline must resetHistory(), load clipEdits, then markSaved() — got reset=%d assign=%d saved=%d", resetAt, assignAt, savedAt)
	}
	if !(resetAt < assignAt && assignAt < savedAt) {
		t.Errorf("refreshTimeline orders resetHistory/markSaved wrongly (reset=%d assign=%d saved=%d) — stale savedSig or history could leak across loads", resetAt, assignAt, savedAt)
	}

	// Keyboard: Ctrl/Cmd+Z undoes, Shift+Ctrl/Cmd+Z and Ctrl/Cmd+Y redo,
	// never from inside a form field.
	if !strings.Contains(js, `if (e.shiftKey) redoEdit(); else undoEdit();`) {
		t.Error("the Ctrl/Cmd+Z keydown handler no longer treats Shift as redo")
	}
	if !strings.Contains(js, `e.key.toLowerCase() === "y"`) || strings.Count(js, "redoEdit();") < 2 {
		t.Error("Ctrl/Cmd+Y no longer redoes")
	}

	// Guards for leaving a dirty copy: project switch confirms first, and the
	// page asks the browser's beforeunload dialog.
	projStart := strings.Index(js, "function selectProject(p) {")
	if projStart < 0 {
		t.Fatal("app.js has no selectProject function")
	}
	projBody := sectionFrom(js, projStart)
	if !strings.Contains(projBody, `if (isDirty() && !window.confirm(t("Discard unsaved timeline changes?"))) return;`) {
		t.Error("selectProject no longer asks before discarding a dirty working copy — switching projects would drop unsaved edits silently")
	}
	// The confirm must sit before the project is assigned — a check after the
	// switch would discard the edits before asking.
	confirmAt := strings.Index(projBody, "Discard unsaved timeline changes?")
	assignProjAt := strings.Index(projBody, "currentProject = p;")
	if confirmAt < 0 || assignProjAt < 0 || confirmAt > assignProjAt {
		t.Error("selectProject confirms after switching currentProject — the edits would already be gone")
	}
	unloadAt := strings.Index(js, `window.addEventListener("beforeunload", (e) => {`)
	if unloadAt < 0 {
		t.Fatal("app.js has no beforeunload guard — closing a tab with unsaved trims would lose them without a prompt")
	}
	unloadBody := sectionFrom(js, unloadAt)
	if !strings.Contains(unloadBody, "if (!isDirty()) return;") {
		t.Error("the beforeunload guard no longer keys on isDirty() — it would either always prompt or never prompt")
	}

	// The two user-facing strings exist in the translation table (the i18n
	// gates hold the reverse direction: an unused key fails there).
	i18n := staticFile(t, "static/i18n.js")
	for _, key := range []string{
		"unsaved changes — Ctrl+Z to undo",
		"Discard unsaved timeline changes?",
	} {
		if !strings.Contains(i18n, `"`+key+`"`) {
			t.Errorf("i18n.js has no translation for %q", key)
		}
	}
}

// sectionFrom returns js from start to the next top-level function declaration,
// so a test can inspect one function's body without anchoring line numbers.
func sectionFrom(js string, start int) string {
	body := js[start:]
	end := len(body)
	for _, marker := range []string{"\nfunction ", "\nasync function "} {
		if i := strings.Index(body[1:], marker); i >= 0 && i+1 < end {
			end = i + 1
		}
	}
	return body[:end]
}

// TestClipPreviewStopsAtItsOutPointAndKeepsItsSpeed pins the preview's two
// corrections to what it actually shows: the element plays the source file,
// so without stopping at source_end it ran past the out point into footage the
// reel cuts away, and without playbackRate a retimed clip played at 1× while
// the strip's playhead assumed the clip's speed. Both are silent visual lies
// about the trim the user is looking at, so both are pinned.
func TestClipPreviewStopsAtItsOutPointAndKeepsItsSpeed(t *testing.T) {
	js := staticFile(t, "static/app.js")

	start := strings.Index(js, "function playClipAt(")
	if start < 0 {
		t.Fatal("app.js has no playClipAt function")
	}
	playBody := sectionFrom(js, start)
	if !strings.Contains(playBody, "const rate = c.speed > 0 ? c.speed : 1;") {
		t.Error("playClipAt no longer derives the preview rate from the clip's speed")
	}
	if !strings.Contains(playBody, `try { video.playbackRate = Math.min(Math.max(rate, 0.0625), 16); } catch (_) { /* unsupported rate */ }`) {
		t.Error("playClipAt no longer applies the clip's speed to the preview player — a retimed clip would preview at 1× while the playhead assumes its speed")
	}

	start = strings.Index(js, `$("clip-preview").addEventListener("timeupdate"`)
	if start < 0 {
		t.Fatal("app.js has no clip-preview timeupdate listener")
	}
	body := js[start:]
	if end := strings.Index(body, "\n});"); end >= 0 {
		body = body[:end]
	}
	// The stop check comes before the playhead update, and it pauses the
	// element (not the strip playhead) at the clip's out point.
	stopAt := strings.Index(body, "if (c.source_end > 0 && video.currentTime >= c.source_end) {")
	pauseAt := strings.Index(body, "video.pause();")
	if stopAt < 0 || pauseAt < 0 {
		t.Fatal("the preview's timeupdate listener no longer stops the element at source_end — playback would run past the clip's out point")
	}
	if pauseAt < stopAt {
		t.Error("timeupdate pauses before the out-point check")
	}
	if !strings.Contains(body, "const shown = c.source_end > 0 ? Math.min(video.currentTime, c.source_end) : video.currentTime;") {
		t.Error("the playhead no longer clamps to source_end — it would be drawn past the clip while the element sits at its out point")
	}
	if !strings.Contains(body, "const p = c.timeline_start + shown * (c.speed > 0 ? c.speed : 1);") {
		t.Error("the playhead position no longer maps the shown source time through the clip's speed")
	}
	if strings.Contains(body, `$("clip-preview").currentTime`) {
		t.Error("the timeupdate listener reads the player through a fresh $(...) lookup again — the element is captured once as video")
	}
}

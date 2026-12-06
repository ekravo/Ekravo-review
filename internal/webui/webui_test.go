package webui

import (
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// TestAPIPathsReturn404 pins the SPA fallback contract: a request under /api
// that no handler matched must be a 404, never the HTML shell.
func TestAPIPathsReturn404(t *testing.T) {
	h := Handler()

	paths := []string{
		"/api",
		"/api/unknown",
		"/api/reviews/not-a-number",
		"/api/nested/deeper/path",
		"/api/../api/missing",
		"/API/MISSING",
		"/api/",
	}
	for _, p := range paths {
		t.Run(p, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))

			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", rec.Code)
			}
			body, _ := io.ReadAll(rec.Body)
			if strings.Contains(strings.ToLower(string(body)), "<!doctype html") {
				t.Fatalf("body served the SPA shell for %s", p)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
			}
		})
	}
}

// TestNonAPIPathsServeSPA keeps the client-side router working.
func TestNonAPIPathsServeSPA(t *testing.T) {
	h := Handler()

	for _, p := range []string{"/", "/reviews", "/repos/ekravo/review", "/some/deep/link"} {
		t.Run(p, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			body, _ := io.ReadAll(rec.Body)
			if !strings.Contains(strings.ToLower(string(body)), "<!doctype html") {
				t.Fatalf("body for %s is not the SPA shell", p)
			}
		})
	}
}

// TestEmbeddedAssetsAreSelfHosted ensures the dashboard makes no third-party
// request: no webfont hosts in the shell and no external origins in the CSP.
func TestEmbeddedAssetsAreSelfHosted(t *testing.T) {
	index, err := embedded.ReadFile("assets/index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	for _, host := range []string{"fonts.googleapis.com", "fonts.gstatic.com"} {
		if strings.Contains(string(index), host) {
			t.Fatalf("index.html still references %s", host)
		}
	}

	for _, origin := range []string{"fonts.googleapis.com", "fonts.gstatic.com", "https://"} {
		if strings.Contains(contentSecurityPolicy, origin) {
			t.Fatalf("content security policy allows %s", origin)
		}
	}
}

// TestStaticAssetServed checks that a real asset is served as itself and not
// rewritten to the shell.
func TestStaticAssetServed(t *testing.T) {
	h := Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body, _ := io.ReadAll(rec.Body)
	if strings.Contains(strings.ToLower(string(body)), "<!doctype html") {
		t.Fatal("app.js was replaced by the SPA shell")
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=3600" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != contentSecurityPolicy {
		t.Fatalf("CSP header = %q", got)
	}
}

// TestMethodNotAllowed documents the non-GET contract for the shell.
func TestMethodNotAllowed(t *testing.T) {
	h := Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
		t.Fatalf("Allow = %q, want \"GET, HEAD\"", got)
	}
}

// readAsset loads an embedded asset for the static guard tests below.
func readAsset(t *testing.T, name string) string {
	t.Helper()
	data, err := embedded.ReadFile(name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(data)
}

// cssRule returns the body of one top-level CSS rule. The stylesheet is
// formatted one declaration group per line, so a rule ends at the first "\n}".
func cssRule(t *testing.T, css, selector string) string {
	t.Helper()
	start := strings.Index(css, "\n"+selector+" {")
	if start < 0 {
		t.Fatalf("selector %q not found in the stylesheet", selector)
	}
	rest := css[start:]
	end := strings.Index(rest, "\n}")
	if end < 0 {
		t.Fatalf("selector %q has no closing brace", selector)
	}
	return rest[:end]
}

// cssBlock returns the body of the first brace-delimited block whose header
// appears in css. Header is the literal text before the opening brace (for
// example ":root" or "@media (max-width: 1180px)").
func cssBlock(t *testing.T, css, header string) string {
	t.Helper()
	start := strings.Index(css, header)
	if start < 0 {
		t.Fatalf("block %q not found in the stylesheet", header)
	}
	open := strings.Index(css[start:], "{")
	if open < 0 {
		t.Fatalf("block %q has no opening brace", header)
	}
	open += start
	depth := 0
	for i := open; i < len(css); i++ {
		switch css[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return css[open+1 : i]
			}
		}
	}
	t.Fatalf("block %q has no closing brace", header)
	return ""
}

// mediaRanges returns the [start,end] byte ranges of every @media block so a
// declaration can be proven to live outside them.
func mediaRanges(css string) [][2]int {
	var out [][2]int
	for i := 0; ; {
		rel := strings.Index(css[i:], "@media")
		if rel < 0 {
			return out
		}
		start := i + rel
		open := strings.Index(css[start:], "{")
		if open < 0 {
			return out
		}
		open += start
		depth := 0
		end := -1
		for k := open; k < len(css); k++ {
			switch css[k] {
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					end = k
				}
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			return out
		}
		out = append(out, [2]int{start, end})
		i = end + 1
	}
}

// cssHexVar parses a "--name: #rrggbb;" declaration out of a rule block and
// returns the channels in 0..1.
func cssHexVar(t *testing.T, block, name string) [3]float64 {
	t.Helper()
	needle := "--" + name + ":"
	start := strings.Index(block, needle)
	if start < 0 {
		t.Fatalf("declaration %q not found in block", needle)
	}
	rest := strings.TrimSpace(block[start+len(needle):])
	end := strings.IndexAny(rest, ";\n")
	if end >= 0 {
		rest = rest[:end]
	}
	value := strings.TrimSpace(rest)
	if len(value) != 7 || value[0] != '#' {
		t.Fatalf("%s = %q, want a #rrggbb hex value", needle, value)
	}
	var rgb [3]float64
	for i := 0; i < 3; i++ {
		v, err := strconv.ParseUint(value[1+2*i:3+2*i], 16, 8)
		if err != nil {
			t.Fatalf("%s = %q: %v", needle, value, err)
		}
		rgb[i] = float64(v) / 255
	}
	return rgb
}

func relativeLuminance(c [3]float64) float64 {
	lin := func(v float64) float64 {
		if v <= 0.04045 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c[0]) + 0.7152*lin(c[1]) + 0.0722*lin(c[2])
}

// contrastRatio is the WCAG 2.x relative-contrast formula.
func contrastRatio(a, b [3]float64) float64 {
	la, lb := relativeLuminance(a), relativeLuminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// TestDashboardCSSPinsAccessibilityGuards pins the R12 fixes. These are static
// assertions, not behaviour tests: there is no CSS harness in this repo, and the
// guards are exactly the lines a later edit would silently undo.
func TestDashboardCSSPinsAccessibilityGuards(t *testing.T) {
	css := readAsset(t, "assets/app.css")

	for _, needle := range []string{
		"--muted-2: #8f8a81",             // AA contrast on the dark panel
		"forced-colors: active",          // high-contrast mode keeps the numbers visible
		"grid-template-columns: 1fr 1fr", // KPI band stays visible at 900-1180px
	} {
		if !strings.Contains(css, needle) {
			t.Fatalf("app.css lost %q", needle)
		}
	}

	// A closed dropdown must leave the tab order and the accessibility tree.
	if menu := cssRule(t, css, ".menu-pop"); !strings.Contains(menu, "visibility: hidden") {
		t.Fatalf(".menu-pop no longer hides itself when closed: %s", menu)
	}

	// Scroll performance: the per-card backdrop-filter must stay gone.
	if card := cssRule(t, css, ".card"); strings.Contains(card, "backdrop-filter:") {
		t.Fatalf(".card reintroduced backdrop-filter: %s", card)
	}

	// Severity must be readable without colour: each level carries a text
	// label, not just a coloured dot.
	for _, rule := range []string{
		".sev-critical::after",
		".sev-high::after",
		".sev-medium::after",
		".sev-low::after",
	} {
		if !strings.Contains(css, rule+" {") {
			t.Fatalf("app.css lost the non-colour severity label %q", rule)
		}
	}

	// The auto-merged KPI must stay visible in the 900-1180px band: the band
	// reflows to two columns and must not hide the last card.
	mid := cssBlock(t, css, "@media (max-width: 1180px)")
	if !strings.Contains(mid, "grid-template-columns: 1fr 1fr") {
		t.Fatalf("the 1180px band no longer reflows the KPI grid: %s", mid)
	}
	if strings.Contains(mid, ".hero-grid .stat:last-child {") {
		t.Fatalf("the 1180px band hides the last KPI card: %s", mid)
	}

	// The contrast variable must be declared at the root, never inside a
	// media query where a narrow viewport could override it.
	root := cssBlock(t, css, ":root")
	if !strings.Contains(root, "--muted-2:") {
		t.Fatal("--muted-2 is not declared in :root")
	}
	decl := strings.Index(css, "--muted-2:")
	for _, r := range mediaRanges(css) {
		if decl > r[0] && decl < r[1] {
			t.Fatalf("--muted-2 is declared inside a media query at byte %d", decl)
		}
	}
}

// TestDashboardMutedTextMeetsWCAGAA computes the real contrast ratio for the
// metadata colour against the panel it sits on. The stylesheet comment claims
// AA, but only a computed ratio keeps that true if either colour is retuned.
func TestDashboardMutedTextMeetsWCAGAA(t *testing.T) {
	css := readAsset(t, "assets/app.css")
	root := cssBlock(t, css, ":root")

	muted := cssHexVar(t, root, "muted-2")
	panel := cssHexVar(t, root, "panel-2")
	if ratio := contrastRatio(muted, panel); ratio < 4.5 {
		t.Fatalf("--muted-2 on --panel-2 contrast = %.2f:1, want >= 4.5:1 (WCAG AA)", ratio)
	}
}

// jsBlock returns the body of the brace-delimited block that starts at the
// first "{" at or after offset. String literals (including template literals)
// are skipped, so a brace inside a message cannot unbalance the scan.
func jsBlock(t *testing.T, js string, offset int) string {
	t.Helper()
	open := strings.IndexByte(js[offset:], '{')
	if open < 0 {
		t.Fatalf("no opening brace after byte %d", offset)
	}
	open += offset
	depth := 0
	var quote byte
	for i := open; i < len(js); i++ {
		switch c := js[i]; {
		case quote != 0:
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '{':
			depth++
		case c == '}':
			depth--
			if depth == 0 {
				return js[open+1 : i]
			}
		}
	}
	t.Fatalf("block starting at byte %d is not closed", open)
	return ""
}

// jsCallArgs returns the text between the parentheses of the call whose opening
// parenthesis is the first "(" at or after offset. It proves a call was made
// from inside another call's argument list (for example controller.abort()
// inside setTimeout(...)).
func jsCallArgs(t *testing.T, js string, offset int) string {
	t.Helper()
	open := strings.IndexByte(js[offset:], '(')
	if open < 0 {
		t.Fatalf("no opening parenthesis after byte %d", offset)
	}
	open += offset
	depth := 0
	var quote byte
	for i := open; i < len(js); i++ {
		switch c := js[i]; {
		case quote != 0:
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				return js[open+1 : i]
			}
		}
	}
	t.Fatalf("call starting at byte %d is not closed", open)
	return ""
}

// jsFunction returns the body of the named function. The signature is matched
// literally, so renaming or deleting the function fails the test instead of
// silently pinning nothing.
func jsFunction(t *testing.T, js, signature string) string {
	t.Helper()
	if got := strings.Count(js, signature); got != 1 {
		t.Fatalf("app.js contains %q %d time(s), want exactly 1", signature, got)
	}
	start := strings.Index(js, signature)
	return jsBlock(t, js, start+len(signature))
}

// TestDashboardJSPinsRaceGuards pins the R13 fixes at the wiring level: each
// guard must live inside the function that owns it, so moving or deleting the
// call fails the test.
//
// Residual limitation: these are static assertions, not behavioural ones. The
// repository has no JS test harness and adding one would add a Node dependency
// to `go test`. Two acceptance criteria therefore remain unproven by execution:
// "hung requests abort after the timeout" (pinned only as "controller.abort()
// runs from the setTimeout callback in api()") and "rapid card clicks render the
// last clicked review" (pinned only as "the exact generation guard appears twice
// in openReview and closeDrawer invalidates it").
func TestDashboardJSPinsRaceGuards(t *testing.T) {
	js := readAsset(t, "assets/app.js")

	// Hung requests must abort: controller.abort() has to run from inside the
	// setTimeout callback, and the request has to carry the controller's signal.
	api := jsFunction(t, js, "async function api(path, options = {})")
	if !strings.Contains(api, "signal: controller.signal") {
		t.Fatal("api() no longer wires the abort signal into fetch")
	}
	timer := strings.Index(api, "setTimeout(")
	if timer < 0 {
		t.Fatal("api() lost its request timeout")
	}
	if args := jsCallArgs(t, api, timer); !strings.Contains(args, "controller.abort()") {
		t.Fatalf("api() no longer passes controller.abort() to setTimeout: %s", args)
	}

	// Rapid card clicks: only the newest response may paint. The exact guard
	// must appear on both the success and the error path of openReview.
	const staleGuard = "if (request !== reviewOpenRequest) return;"
	openReview := jsFunction(t, js, "async function openReview(id)")
	if got := strings.Count(openReview, staleGuard); got < 2 {
		t.Fatalf("openReview has %d stale-response guards, want at least 2", got)
	}
	if !strings.Contains(openReview, "++reviewOpenRequest") {
		t.Fatal("openReview no longer claims a new request generation")
	}
	if !strings.Contains(jsFunction(t, js, "function closeDrawer()"), "reviewOpenRequest += 1;") {
		t.Fatal("closeDrawer no longer invalidates in-flight detail requests")
	}

	// Stale overview responses use the same generation pattern.
	if overview := jsFunction(t, js, "async function loadOverview(silent = false)"); !strings.Contains(overview, "if (request !== overviewRequest) return;") {
		t.Fatal("loadOverview no longer drops stale overview responses")
	}

	// Concurrent watch toggles are serialised by one busy flag that must be set
	// and cleared in the same function, or a rejected PUT leaves the UI stuck.
	flush := jsFunction(t, js, "async function flushWatch()")
	for _, needle := range []string{"watchState.busy = true;", "watchState.busy = false;"} {
		if !strings.Contains(flush, needle) {
			t.Fatalf("flushWatch lost %q", needle)
		}
	}
	if !strings.Contains(flush, "} finally {") {
		t.Fatal("flushWatch no longer clears the busy flag in a finally block")
	}

	// Settings switches must reflect and persist their state, and a failed
	// storage write must roll the control back. Each call is pinned inside the
	// function that makes it.
	apply := jsFunction(t, js, "function applySetting(env, on)")
	if !strings.Contains(apply, "persistSettingOverrides(overrides)") {
		t.Fatal("applySetting no longer persists the override")
	}
	if !strings.Contains(apply, "state.settings[env] = previous;") ||
		!strings.Contains(apply, "paintSetting(env, previous);") {
		t.Fatal("applySetting no longer rolls the control back when storage rejects the write")
	}
	persist := jsFunction(t, js, "function persistSettingOverrides(overrides)")
	if !strings.Contains(persist, "window.localStorage.setItem(SETTINGS_KEY,") {
		t.Fatal("persistSettingOverrides no longer writes SETTINGS_KEY")
	}
	if load := jsFunction(t, js, "function settingOverrides()"); !strings.Contains(load, "window.localStorage.getItem(SETTINGS_KEY)") {
		t.Fatal("settingOverrides no longer reads SETTINGS_KEY")
	}
	if !strings.Contains(js, "if (!applySetting(env, next)) {") {
		t.Fatal("the settings switch no longer calls applySetting")
	}

	// The focus trap and the chart tooltip stay wired to their call sites.
	if !strings.Contains(js, "trapDrawerFocus") {
		t.Fatal("app.js lost the focus trap for the open drawer")
	}
	if !strings.Contains(js, "chartTip") {
		t.Fatal("app.js lost the reusable chart tooltip")
	}
}

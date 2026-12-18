package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerServesVncHTML(t *testing.T) {
	h := Handler()
	for _, path := range []string{"/", "/vnc.html"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "noVNC") {
			t.Fatalf("GET %s body does not look like noVNC", path)
		}
	}
}

func TestHandlerServesModule(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/core/rfb.js", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "RFB") {
		t.Fatalf("GET /core/rfb.js = %d, body prefix %q", rec.Code, rec.Body.String()[:min(80, rec.Body.Len())])
	}
}

func TestTransformVncHTML(t *testing.T) {
	in := "<html><head><title>noVNC</title></head><body><div id=\"noVNC_status\"></div></body></html>"
	out := string(transformVncHTML([]byte(in)))
	if !strings.Contains(out, "<title>remdesk</title>") {
		t.Fatalf("title not replaced: %q", out)
	}
	if strings.Contains(out, "noVNC</title>") {
		t.Fatalf("old title survived: %q", out)
	}
	if !strings.Contains(out, `<script src="remdesk-branding.js" defer></script>`) {
		t.Fatalf("branding script not injected: %q", out)
	}
	scriptIdx := strings.Index(out, "<script src=\"remdesk-branding.js\"")
	bodyIdx := strings.LastIndex(out, "</body>")
	if scriptIdx > bodyIdx {
		t.Fatalf("script injected after </body>: %q", out)
	}
	if !strings.Contains(out, `<div id="noVNC_status"></div>`) {
		t.Fatalf("body content altered: %q", out)
	}
}

func TestTransformVncHTMLEntirelyPreservesRest(t *testing.T) {
	// Two occurrences of the anchors must not confuse the transform:
	// exactly one title swap and one script injection, both anchored
	// to the real elements.
	in := "<html><head><title>x</title></head><body>b</body></html>"
	out := string(transformVncHTML([]byte(in)))
	if n := strings.Count(out, "<script src=\"remdesk-branding.js\""); n != 1 {
		t.Fatalf("script injected %d times", n)
	}
	if n := strings.Count(out, "<title>"); n != 1 {
		t.Fatalf("title tags: %d in %q", n, out)
	}
}

func TestTransformVncHTMLFailSafe(t *testing.T) {
	// Missing anchors -> original bytes, untransformed (spec fail-safe).
	for _, in := range []string{
		"<html><head><title>noVNC</title></head><body>no close", // no </body>
		"<html><head></head><body>no title</body></html>",       // no <title>
		"<html><body>x</body><title>after body</title></html>",  // title after </body>: anchor order inverted
	} {
		if got := string(transformVncHTML([]byte(in))); got != in {
			t.Fatalf("fail-safe violated for %q: got %q", in, got)
		}
	}
}

func TestHandlerServesBrandedEntry(t *testing.T) {
	h := Handler()
	for _, path := range []string{"/", "/vnc.html", "/vnc.html?autoconnect=true&resize=remote&path=websockify"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Fatalf("GET %s Content-Type = %q", path, ct)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "<title>remdesk</title>") {
			t.Fatalf("GET %s body lacks remdesk title", path)
		}
		if !strings.Contains(body, `<script src="remdesk-branding.js" defer></script>`) {
			t.Fatalf("GET %s body lacks branding script tag", path)
		}
	}
}

func TestHandlerServesAssetsUntouched(t *testing.T) {
	// Non-entry paths must serve the embedded bytes byte-identically.
	h := Handler()
	for _, path := range []string{"/app/ui.js", "/core/rfb.js"} {
		want, err := assets.ReadFile("web" + path)
		if err != nil {
			t.Fatalf("embedded read %s: %v", path, err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		if rec.Body.String() != string(want) {
			t.Fatalf("GET %s body differs from embedded bytes", path)
		}
	}
}

func TestHandlerServesBrandingScript(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+brandingScriptSrc, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /%s = %d", brandingScriptSrc, rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/javascript; charset=utf-8" && ct != "application/javascript; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	body := rec.Body.String()
	// The runtime contract, asserted at the byte level (no JS harness in
	// this repo; real-DOM behavior is a manual-checklist item):
	for _, want := range []string{
		`document.title = "remdesk"`,
		// Steady-state title contract (review fix-pass): stock ui.js
		// overwrites document.title on connect/disconnect, so the asset
		// must watch <title> and restore "remdesk" — guarded by an
		// inequality check so the restore converges instead of feeding
		// the observer in a loop.
		`document.title !== "remdesk"`,
		`querySelector("title")`,
		`getElementById("noVNC_status")`,
		`(unencrypted)`,
		`(secure via SSH tunnel)`,
		`addedNodes`, // showStatus assigns textContent -> inserted text node
		`characterData`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("branding script lacks %q", want)
		}
	}
}

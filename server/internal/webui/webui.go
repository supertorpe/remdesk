package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed web
var assets embed.FS

// brandingScriptSrc is the asset injected into the entry page and served by
// Task 2. Keep in sync with server/internal/webui/web/remdesk-branding.js.
const brandingScriptSrc = "remdesk-branding.js"

// transformVncHTML applies remdesk branding to the vendored noVNC entry
// page: the <title> content becomes "remdesk" and the branding script is
// injected before </body>. Fail-safe: if either anchor is missing (vendored
// markup drift after a noVNC upgrade), the original bytes are returned
// untransformed — a stock noVNC page beats a broken remdesk page.
func transformVncHTML(b []byte) []byte {
	s := string(b)
	titleOpen := strings.Index(s, "<title>")
	titleClose := strings.Index(s, "</title>")
	bodyClose := strings.LastIndex(s, "</body>")
	if titleOpen < 0 || titleClose < 0 || titleClose < titleOpen ||
		bodyClose < 0 || titleClose > bodyClose {
		return b
	}
	// Inject before </body> first: the title region precedes it, so the
	// original title indices stay valid for the second edit.
	s = s[:bodyClose] + `<script src="` + brandingScriptSrc + `" defer></script>` + "\n " + s[bodyClose:]
	s = s[:titleOpen] + "<title>remdesk</title>" + s[titleClose+len("</title>"):]
	return []byte(s)
}

func Handler() http.Handler {
	sub, err := fs.Sub(assets, "web")
	if err != nil {
		panic(err) // embedded tree is compile-time fixed
	}
	entry, err := fs.ReadFile(assets, "web/vnc.html")
	if err != nil {
		panic(err) // embedded tree is compile-time fixed
	}
	branded := transformVncHTML(entry)
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The launcher opens /vnc.html?autoconnect=... — match on path
		// only; query strings are irrelevant to the page bytes.
		if r.URL.Path == "/" || r.URL.Path == "/vnc.html" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(branded)
			return
		}
		fileServer.ServeHTTP(w, r)
	})
}

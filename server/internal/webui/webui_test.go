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

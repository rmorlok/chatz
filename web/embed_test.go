//go:build web

package web

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestBuiltShell(t *testing.T) {
	h := Handler()
	request := func(method, path string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d", method, path, w.Code, status)
		}
		return w
	}
	root := request(http.MethodGet, "/", 200)
	index := root.Body.String()
	if !strings.Contains(index, `<div id="root">`) || root.Header().Get("Cache-Control") != "no-cache" {
		t.Fatal("expected the revalidated Vite entry point")
	}
	for _, path := range []string{"/chat", "/archive", "/plugins", "/chat/cnv_7Ks9mPqR2xvN3bXY?view=1"} {
		if request("GET", path, 200).Body.String() != index {
			t.Fatalf("deep link %s did not serve the shell", path)
		}
	}
	if request("HEAD", "/chat", 200).Body.Len() != 0 {
		t.Fatal("HEAD returned a body")
	}
	for _, path := range []string{"/api", "/api/unknown?query=1", "/auth", "/auth/callback", "/api/chats/events", "/readyz", "/assets/", "/assets/missing.js", "/assets/../index.html", "/chat/a/b", "/other"} {
		request("GET", path, 404)
	}
	request("POST", "/chat", 404)
	links := regexp.MustCompile(`(?:href|src)="(/assets/[^"]+)"`).FindAllStringSubmatch(index, -1)
	if len(links) == 0 {
		t.Fatal("missing Vite assets")
	}
	for _, link := range links {
		w := request("GET", link[1], 200)
		if w.Body.Len() == 0 || w.Body.String() == index || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
			t.Errorf("expected fingerprinted asset for %s", link[1])
		}
	}
	if request("GET", "/assets/licenses.md", 200).Header().Get("Cache-Control") != "no-cache" {
		t.Fatal("license file is not fingerprinted")
	}
}

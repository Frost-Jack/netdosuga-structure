package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"testing"

	"example.com/netdosuga/gateway/internal/observe"
)

func TestWebAssetURLsMatchServedContent(t *testing.T) {
	mux := http.NewServeMux()
	(&gateway{}).registerShop(mux, observe.NewHTTPMetrics("asset-cache-test"))
	page := httptest.NewRecorder()
	mux.ServeHTTP(page, httptest.NewRequest("GET", "/", nil))
	links := regexp.MustCompile(`(?:src|href)="(/(?:app.js|style.css)\?v=[a-f0-9]{16})"`).FindAllStringSubmatch(page.Body.String(), -1)
	if len(links) != 2 {
		t.Fatalf("expected content-versioned script and stylesheet, got %d", len(links))
	}
	for _, link := range links {
		uri, err := url.Parse(link[1])
		if err != nil {
			t.Fatal(err)
		}
		asset, err := webFiles.ReadFile("web" + uri.Path)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(asset)
		if uri.Query().Get("v") != fmt.Sprintf("%x", digest[:8]) {
			t.Fatalf("asset version does not identify embedded content: %s", uri.Path)
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest("GET", link[1], nil))
		if response.Code != 200 || response.Header().Get("Cache-Control") != "no-cache" || !bytes.Equal(response.Body.Bytes(), asset) {
			t.Fatalf("versioned asset must serve current content and revalidate: %s", uri.Path)
		}
	}
}

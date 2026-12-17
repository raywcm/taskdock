package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchLatestRelease(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Fatalf("method = %s, want HEAD", r.Method)
		}
		if r.URL.Path != "/releases/latest" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		http.Redirect(w, r, "/releases/tag/v0.10.25", http.StatusFound)
	}))
	defer server.Close()
	client := &http.Client{CheckRedirect: versionHTTPClient.CheckRedirect}
	got, err := fetchLatestRelease(context.Background(), client, server.URL+"/releases/latest")
	if err != nil || got != "v0.10.25" {
		t.Fatalf("fetchLatestRelease = %q, %v", got, err)
	}
}

func TestFetchLatestReleaseRejectsUnexpectedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client := &http.Client{CheckRedirect: versionHTTPClient.CheckRedirect}
	if _, err := fetchLatestRelease(context.Background(), client, server.URL+"/releases/latest"); err == nil {
		t.Fatal("expected error without redirect location")
	}
}

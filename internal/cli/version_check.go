package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

const latestReleaseURL = "https://github.com/raywcm/taskdock/releases/latest"

var versionHTTPClient = &http.Client{
	Timeout: 3 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func fetchLatestRelease(ctx context.Context, client *http.Client, latestURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, latestURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "taskdock/"+Version)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return "", fmt.Errorf("latest release probe returned HTTP %d", resp.StatusCode)
	}
	location := resp.Header.Get("Location")
	if location == "" {
		return "", fmt.Errorf("latest release probe returned no location")
	}
	u, err := url.Parse(location)
	if err != nil {
		return "", err
	}
	tag := path.Base(strings.TrimSuffix(u.Path, "/"))
	if !strings.HasPrefix(tag, "v") || len(tag) < 2 {
		return "", fmt.Errorf("unexpected latest release tag %q", tag)
	}
	return tag, nil
}

var latestVersionCache struct {
	sync.Mutex
	value string
	ok    bool
}

func checkLatestVersion(ctx context.Context) (string, error) {
	latestVersionCache.Lock()
	if latestVersionCache.ok {
		value := latestVersionCache.value
		latestVersionCache.Unlock()
		return value, nil
	}
	latestVersionCache.Unlock()
	latest, err := fetchLatestRelease(ctx, versionHTTPClient, latestReleaseURL)
	if err != nil {
		return "", err
	}
	latestVersionCache.Lock()
	latestVersionCache.value = latest
	latestVersionCache.ok = true
	latestVersionCache.Unlock()
	return latest, nil
}

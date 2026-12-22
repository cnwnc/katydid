package mb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type requests struct {
	URIs []string
}

func fixtureServer(t *testing.T) (*httptest.Server, *requests) {
	t.Helper()
	seen := &requests{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		seen.URIs = append(seen.URIs, r.URL.RequestURI())
		name := "unknown"
		if r.URL.Path == "/ws/2/release" {
			q := r.URL.Query().Get("query")
			switch {
			case contains(q, "Drukqs"):
				name = "search-drukqs.json"
			case contains(q, "No Absolutes"):
				name = "search-gaza.json"
			case contains(q, "Saetia"):
				name = "search-saetia.json"
			}
		} else if id, ok := cutPrefix(r.URL.Path, "/ws/2/release/"); ok {
			switch id {
			case "a3a96dde-8af3-3622-a936-4ac3af501e1d":
				name = "release-drukqs.json"
			case "d021d222-c3e9-44ae-a202-39bb78d6ca0f":
				name = "release-gaza.json"
			case "a18a94c5-03e2-421f-859c-97f076a7674d":
				name = "release-saetia.json"
			}
		}
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Errorf("no fixture for %s: %v", r.URL.RequestURI(), err)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, seen
}

func contains(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}

func cutPrefix(s, prefix string) (string, bool) {
	if len(s) >= len(prefix) && s[:len(prefix)] == prefix {
		return s[len(prefix):], true
	}
	return "", false
}

func newTestClient(serverURL, cacheDir string) *Client {
	client := New(serverURL, cacheDir, false)
	client.SetRequestInterval(5 * time.Millisecond)
	return client
}

func TestBuildQueryFields(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"artist empty", BuildQuery("", "Album"), `release:"Album"`},
		{"album empty", BuildQuery("Artist", ""), `artist:"Artist"`},
		{"both empty", BuildQuery("", ""), ""},
		{"group artist empty", BuildGroupQuery("", "Album"), `releasegroup:"Album"`},
		{"album query", BuildAlbumQuery("Album"), `release:"Album"`},
		{"group album query", BuildGroupAlbumQuery("Album"), `releasegroup:"Album"`},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

func TestTopGenresLimit(t *testing.T) {
	release := &Release{Genres: []Genre{
		{Name: "ambient", Count: 2},
		{Name: "electronic", Count: 1},
	}}
	if got := release.TopGenres(0); len(got) != 0 {
		t.Errorf("TopGenres(0) = %v, want len 0", got)
	}
	if got := release.TopGenres(1); len(got) != 1 {
		t.Errorf("TopGenres(1) = %v, want len 1", got)
	}
	if got := release.TopGenres(5); len(got) != 2 {
		t.Errorf("TopGenres(5) = %v, want len 2", got)
	}
}

func TestNoCacheDoesNotWrite(t *testing.T) {
	server, _ := fixtureServer(t)
	cacheDir := t.TempDir()
	client := newTestClient(server.URL, cacheDir)
	client.noCache = true

	if _, err := client.SearchReleases(context.Background(), BuildQuery("Saetia", "Saetia")); err != nil {
		t.Fatalf("search: %v", err)
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("read cache dir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("cache dir has %d entries, want 0", len(entries))
	}
}

func TestCorruptCacheRefetches(t *testing.T) {
	server, seen := fixtureServer(t)
	cacheDir := t.TempDir()
	client := newTestClient(server.URL, cacheDir)

	query := BuildQuery("Saetia", "Saetia")
	path := "/ws/2/release?query=" + url.QueryEscape(query) + "&fmt=json&limit=50"
	cacheFile := client.cachePath(server.URL + path)
	if err := os.WriteFile(cacheFile, []byte("{not json"), 0o644); err != nil {
		t.Fatalf("write corrupt cache: %v", err)
	}

	if _, err := client.SearchReleases(context.Background(), query); err != nil {
		t.Fatalf("search with corrupt cache: %v", err)
	}
	if len(seen.URIs) != 1 {
		t.Errorf("requests: got %d, want 1", len(seen.URIs))
	}
	data, err := os.ReadFile(cacheFile)
	if err != nil {
		t.Fatalf("read cache file: %v", err)
	}
	if !json.Valid(data) {
		t.Errorf("cache file does not contain valid JSON: %q", data)
	}
}

func TestSearchReleasesParsesFixture(t *testing.T) {
	server, _ := fixtureServer(t)
	client := newTestClient(server.URL, "")

	releases, err := client.SearchReleases(context.Background(), BuildQuery("Aphex Twin", "Drukqs"))
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(releases) < 5 {
		t.Fatalf("releases: got %d, want >= 5", len(releases))
	}
	if releases[0].Title != "Drukqs" || releases[0].Artist() != "Aphex Twin" {
		t.Errorf("first release: %s / %s", releases[0].Artist(), releases[0].Title)
	}
	if releases[0].ReleaseGroup == nil || releases[0].ReleaseGroup.ID == "" {
		t.Errorf("release group missing on first release")
	}
}

func TestLookupReleaseParsesFixture(t *testing.T) {
	server, _ := fixtureServer(t)
	client := newTestClient(server.URL, "")

	release, err := client.LookupRelease(context.Background(), "a3a96dde-8af3-3622-a936-4ac3af501e1d")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if release.Title != "Drukqs" || release.Artist() != "Aphex Twin" {
		t.Errorf("release: %s / %s", release.Artist(), release.Title)
	}
	tracks := release.FlattenedTracks()
	if len(tracks) != 30 {
		t.Fatalf("flattened tracks: got %d, want 30", len(tracks))
	}
	if tracks[0].Title != "Jynweythek" {
		t.Errorf("track 1: got %q, want Jynweythek", tracks[0].Title)
	}
	if tracks[17].Title != "Lornaderek" {
		t.Errorf("track 18: got %q, want Lornaderek", tracks[17].Title)
	}
	if release.Media[0].Position == release.Media[1].Position {
		t.Errorf("media positions not distinct: %d, %d", release.Media[0].Position, release.Media[1].Position)
	}
}

func TestCacheHits(t *testing.T) {
	server, seen := fixtureServer(t)
	cacheDir := t.TempDir()
	client := newTestClient(server.URL, cacheDir)

	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := client.SearchReleases(ctx, BuildQuery("Saetia", "Saetia")); err != nil {
			t.Fatalf("search %d: %v", i, err)
		}
	}
	if len(seen.URIs) != 1 {
		t.Errorf("requests: got %d, want 1 (second served from cache)", len(seen.URIs))
	}

	noCacheClient := newTestClient(server.URL, cacheDir)
	noCacheClient.noCache = true
	if _, err := noCacheClient.SearchReleases(ctx, BuildQuery("Saetia", "Saetia")); err != nil {
		t.Fatalf("no-cache search: %v", err)
	}
	if len(seen.URIs) != 2 {
		t.Errorf("requests after no-cache: got %d, want 2", len(seen.URIs))
	}
}

func TestThrottle(t *testing.T) {
	server, _ := fixtureServer(t)
	client := New(server.URL, "", false)
	client.SetRequestInterval(50 * time.Millisecond)

	start := time.Now()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := client.SearchReleases(ctx, BuildQuery("Saetia", "Saetia")); err != nil {
			t.Fatalf("search %d: %v", i, err)
		}
	}
	elapsed := time.Since(start)
	if elapsed < 100*time.Millisecond {
		t.Errorf("3 requests took %v, want >= 100ms at 50ms interval", elapsed)
	}
}

func TestHTTPErrorFailsLoud(t *testing.T) {
	const busy = `{"error": "The MusicBrainz web server is currently busy. Please try again later."}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(busy))
	}))
	t.Cleanup(server.Close)
	client := newTestClient(server.URL, "")
	client.SetMaxRetries(0)

	_, err := client.SearchReleases(context.Background(), "artist:\"x\"")
	if err == nil {
		t.Fatalf("search against 503: got nil error, want failure")
	}
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error type: got %T, want *mb.HTTPError", err)
	}
	wantURL := server.URL + "/ws/2/release?query=" + url.QueryEscape("artist:\"x\"") + "&fmt=json&limit=50"
	if httpErr.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status code: got %d, want %d", httpErr.StatusCode, http.StatusServiceUnavailable)
	}
	if httpErr.StatusText != "503 Service Unavailable" {
		t.Errorf("status text: got %q, want %q", httpErr.StatusText, "503 Service Unavailable")
	}
	if httpErr.RequestURL != wantURL {
		t.Errorf("request URL: got %q, want %q", httpErr.RequestURL, wantURL)
	}
	if httpErr.Body != busy {
		t.Errorf("body: got %q, want %q", httpErr.Body, busy)
	}
	if httpErr.RetryAfter != 2*time.Second {
		t.Errorf("Retry-After: got %s, want 2s", httpErr.RetryAfter)
	}
	if got, want := httpErr.Message(), "The MusicBrainz web server is currently busy. Please try again later."; got != want {
		t.Errorf("message: got %q, want %q", got, want)
	}
	if got := (&HTTPError{Body: "busy"}).Message(); got != "busy" {
		t.Errorf("raw message fallback: got %q, want %q", got, "busy")
	}
	oldShape := "get " + wantURL + ": status 503 Service Unavailable: " + busy
	if !strings.Contains(err.Error(), oldShape) {
		t.Errorf("Error() shape: got %q, want it to contain %q", err.Error(), oldShape)
	}
}

func TestRetryRecoversFrom503(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte("overloaded"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"releases": []}`))
	}))
	t.Cleanup(server.Close)
	client := newTestClient(server.URL, "")
	var notices []RetryNotice
	client.SetRetryNotify(func(n RetryNotice) {
		notices = append(notices, n)
	})

	releases, err := client.SearchReleases(context.Background(), "artist:\"x\"")
	if err != nil {
		t.Fatalf("search after 503s: %v", err)
	}
	if len(releases) != 0 {
		t.Errorf("releases: %+v", releases)
	}
	if calls != 3 {
		t.Errorf("calls = %d, want 3 (two 503s then success)", calls)
	}
	if len(notices) != 2 {
		t.Fatalf("notices: got %d, want 2", len(notices))
	}
	for i, n := range notices {
		if n.Retry != i+1 {
			t.Errorf("notice %d: retry = %d, want %d", i, n.Retry, i+1)
		}
		if n.Wait <= 0 {
			t.Errorf("notice %d: wait = %s, want > 0", i, n.Wait)
		}
		if n.Err == nil {
			t.Errorf("notice %d: err = nil", i)
		}
	}
}

func TestRetryGivesUpAfterMax(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(server.Close)
	client := newTestClient(server.URL, "")
	client.SetMaxRetries(2)

	_, err := client.SearchReleases(context.Background(), "artist:\"x\"")
	if err == nil {
		t.Fatalf("persistent 502: got nil error, want failure")
	}
	if want := 3; calls != want {
		t.Errorf("calls = %d, want %d (first attempt plus retries)", calls, want)
	}
	if !strings.Contains(err.Error(), "502") {
		t.Errorf("error should mention the status: %v", err)
	}
}

func TestRetryHonorsRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	client := newTestClient(server.URL, "")
	client.SetMaxRetries(1)

	start := time.Now()
	_, err := client.SearchReleases(context.Background(), "artist:\"x\"")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("persistent 503: got nil error, want failure")
	}
	// The computed backoff (5ms) is smaller than Retry-After (1s), so the
	// wait must stretch to at least the Retry-After floor.
	if elapsed < time.Second {
		t.Errorf("elapsed %v < 1s; Retry-After was not honored", elapsed)
	}
}

package api_test

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/MaineK00n/vuls-data-update/pkg/fetch/debian/tracker/api"
	utiltest "github.com/MaineK00n/vuls-data-update/pkg/fetch/util/test"
)

func TestFetch(t *testing.T) {
	tests := []struct {
		name     string
		testdata string
		cacheKey string
		hasError bool
	}{
		{
			name:     "happy path",
			testdata: "testdata/fixtures/advisory.json",
		},
		{
			name:     "cache key",
			testdata: "testdata/fixtures/advisory.json",
			cacheKey: "t2969480",
		},
		{
			name:     "cache key that would add a parameter",
			testdata: "testdata/fixtures/advisory.json",
			cacheKey: "a&b=c",
			hasError: true,
		},
		{
			name:     "invalid json",
			testdata: "testdata/fixtures/invalid.json",
			hasError: true,
		},
		{
			name:     "404 not found",
			testdata: "",
			hasError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.testdata == "" {
					http.NotFound(w, r)
					return
				}
				// The key, and nothing else, is the query string: it is what
				// the CDN tells its objects apart by.
				want := ""
				if tt.cacheKey != "" {
					want = "nocache=" + tt.cacheKey
				}
				if r.URL.RawQuery != want {
					http.Error(w, "Bad Request", http.StatusBadRequest)
					return
				}
				http.ServeFile(w, r, tt.testdata)
			}))
			dir := t.TempDir()
			err := api.Fetch(api.WithHTTPClient(ts.Client()), api.WithDir(dir), api.WithRetry(0), api.WithCacheKey(tt.cacheKey))
			switch {
			case err != nil && !tt.hasError:
				t.Error("unexpected error:", err)
			case err == nil && tt.hasError:
				t.Error("expected error has not occurred")
			case err != nil && tt.hasError:
				// error was expected and occurred, test passed
				return
			default:
				if err := utiltest.Diff(filepath.Join("testdata", "golden"), dir); err != nil {
					t.Error("unexpected error:", err)
				}
			}
		})
	}
}

package api_test

import (
	"bytes"
	"cmp"
	"encoding/json/v2"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MaineK00n/vuls-data-update/pkg/fetch/fedora/api"
	utiltest "github.com/MaineK00n/vuls-data-update/pkg/fetch/util/test"
)

func TestFetch(t *testing.T) {
	tests := []struct {
		name       string
		releases   []string
		allowEmpty bool
		// since is the time given to WithSince; zero leaves the fetch whole.
		since time.Time
		// cut lists path prefixes whose first response is cut off partway
		// through its body.
		cut   []string
		retry int
		// golden names the golden tree, where a case writes what another does.
		golden   string
		hasError bool
	}{
		{
			name:     "happy",
			releases: []string{"__current__", "__pending__", "__archived__"},
		},
		{
			// Bodhi and Koji now and then reset a connection partway through
			// a body. The first page of updates and the first answer of Koji
			// are cut off here, each is asked for again, and the fetch comes
			// out as if neither had been cut.
			name:     "cut-body",
			releases: []string{"__current__", "__pending__", "__archived__"},
			cut:      []string{"/updates", "/kojihub"},
			retry:    1,
			golden:   "happy",
		},
		{
			// F38C has no security update, so a run over it alone fetches
			// nothing, and that has failed...
			name:     "no-updates",
			releases: []string{"F38C"},
			hasError: true,
		},
		{
			// ...unless the run is one release of several whose results the
			// caller merges.
			name:       "no-updates-allow-empty",
			releases:   []string{"F38C"},
			allowEmpty: true,
		},
		{
			// Of the three updates of F38, one was submitted and modified
			// after 02:18:32, one was only pushed after it and comes from
			// that filter alone, and the third was pushed a second before.
			name:     "since",
			releases: []string{"F38"},
			since:    time.Date(2023, 11, 24, 2, 18, 32, 0, time.UTC),
		},
		{
			// A time before every update gives what a whole fetch gives: an
			// update returned by more than one filter is written once.
			name:     "since-before-all",
			releases: []string{"__current__", "__pending__", "__archived__"},
			since:    time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
			golden:   "happy",
		},
		{
			// Bodhi reads the time as UTC, whatever zone it was given in.
			name:     "since-other-zone",
			releases: []string{"F38"},
			since:    time.Date(2023, 11, 24, 11, 18, 32, 0, time.FixedZone("JST", 9*60*60)),
			golden:   "since",
		},
		{
			// Nothing changed since: a failure, as any run that wrote
			// nothing...
			name:     "since-after-all",
			releases: []string{"F38"},
			since:    time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
			hasError: true,
		},
		{
			// ...unless the caller lays the result over an earlier one.
			name:       "since-after-all-allow-empty",
			releases:   []string{"F38"},
			since:      time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
			allowEmpty: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			// filters counts the requests for updates by the date filter
			// they carry, "" for none.
			filters := make(map[string]int)
			cut := make(map[string]*cutWriter, len(tt.cut))
			for _, p := range tt.cut {
				cut[p] = nil
			}
			ts := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				for p, cw := range cut {
					if cw == nil && strings.HasPrefix(r.URL.Path, p) {
						cut[p] = &cutWriter{ResponseWriter: w, left: 16}
						w = cut[p]
					}
				}
				mu.Unlock()

				switch {
				case strings.HasPrefix(r.URL.Path, "/releases"):
					type releasePage struct {
						Releases    []any `json:"releases"`
						Page        int   `json:"page"`
						Pages       int   `json:"pages"`
						RowsPerPage int   `json:"rows_per_page"`
						Total       int   `json:"total"`
					}

					f, err := os.Open("testdata/fixtures/releases/releases.json")
					if err != nil {
						http.Error(w, "Internal Server Error", http.StatusInternalServerError)
						return
					}
					defer f.Close()

					var p releasePage
					if err := json.UnmarshalRead(f, &p); err != nil {
						http.Error(w, "Internal Server Error", http.StatusInternalServerError)
						return
					}

					page, err := strconv.Atoi(r.URL.Query().Get("page"))
					if err != nil || page < 1 {
						http.Error(w, "Bad Request", http.StatusBadRequest)
						return
					}
					rows, err := strconv.Atoi(r.URL.Query().Get("rows_per_page"))
					if err != nil || rows < 0 {
						http.Error(w, "Bad Request", http.StatusBadRequest)
						return
					}
					pages := p.Total / rows
					if p.Total%rows != 0 {
						pages++
					}
					p.Page = page
					p.RowsPerPage = rows
					p.Pages = pages

					start := (page - 1) * rows
					end := start + rows
					if start > len(p.Releases) {
						start, end = 0, 0
					} else if end > len(p.Releases) {
						end = len(p.Releases)
					}
					p.Releases = p.Releases[start:end]

					bs, err := json.Marshal(p)
					if err != nil {
						http.Error(w, "Internal Server Error", http.StatusInternalServerError)
						return
					}
					http.ServeContent(w, r, fmt.Sprintf("index.html?page=%d&rows_per_page=%d", page, rows), time.Now(), bytes.NewReader(bs))
				case strings.HasPrefix(r.URL.Path, "/updates"):
					type advisoryPage struct {
						Updates        []any `json:"updates"`
						Page           int   `json:"page"`
						Pages          int   `json:"pages"`
						RowsPerPage    int   `json:"rows_per_page"`
						Total          int   `json:"total"`
						Chrome         bool  `json:"chrome"`
						DisplayUser    bool  `json:"display_user"`
						DisplayRequest bool  `json:"display_request"`
						Package        any   `json:"package"`
					}

					release := r.URL.Query().Get("releases")
					f, err := os.Open(fmt.Sprintf("testdata/fixtures/updates/%s.json", release))
					if err != nil {
						if os.IsNotExist(err) {
							http.Error(w, "Bad Request", http.StatusBadRequest)
							return
						}
						http.Error(w, "Internal Server Error", http.StatusInternalServerError)
						return
					}
					defer f.Close()

					var us []any
					if err := json.UnmarshalRead(f, &us); err != nil {
						http.Error(w, "Internal Server Error", http.StatusInternalServerError)
						return
					}

					// Each date filter keeps the updates that have that date,
					// at or after the time asked for.
					var filter string
					for param, field := range map[string]string{"submitted_since": "date_submitted", "modified_since": "date_modified", "pushed_since": "date_pushed"} {
						v := r.URL.Query().Get(param)
						if v == "" {
							continue
						}
						filter += param
						since, err := time.Parse("2006-01-02T15:04:05", v)
						if err != nil {
							http.Error(w, "Bad Request", http.StatusBadRequest)
							return
						}
						us = slices.DeleteFunc(us, func(u any) bool {
							m, _ := u.(map[string]any)
							s, _ := m[field].(string)
							d, err := time.Parse("2006-01-02 15:04:05", s)
							return err != nil || d.Before(since)
						})
					}

					mu.Lock()
					filters[filter]++
					mu.Unlock()

					page, err := strconv.Atoi(r.URL.Query().Get("page"))
					if err != nil || page < 1 {
						http.Error(w, "Bad Request", http.StatusBadRequest)
						return
					}
					rows, err := strconv.Atoi(r.URL.Query().Get("rows_per_page"))
					if err != nil || rows < 0 {
						http.Error(w, "Bad Request", http.StatusBadRequest)
						return
					}

					p := advisoryPage{
						Updates:     us,
						Page:        page,
						RowsPerPage: rows,
						Total:       len(us),
					}
					pages := p.Total / rows
					if p.Total%rows != 0 {
						pages++
					}
					p.Pages = pages

					start := (page - 1) * rows
					end := start + rows
					if start > len(p.Updates) {
						start, end = 0, 0
					} else if end > len(p.Updates) {
						end = len(p.Updates)
					}
					p.Updates = p.Updates[start:end]

					buf := new(bytes.Buffer)
					if err := json.MarshalWrite(buf, p); err != nil {
						http.Error(w, "Internal Server Error", http.StatusInternalServerError)
						return
					}
					http.ServeContent(w, r, fmt.Sprintf("index.html?releases=%s&type=security&page=%d&rows_per_page=%d", release, page, rows), time.Now(), bytes.NewReader(buf.Bytes()))
				case strings.HasPrefix(r.URL.Path, "/kojihub"):
					bs, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, "Internal Server Error", http.StatusInternalServerError)
						return
					}

					type methodCall struct {
						MethodName string `xml:"methodName"`
					}
					var c methodCall
					if err := xml.Unmarshal(bs, &c); err != nil {
						http.Error(w, "Internal Server Error", http.StatusInternalServerError)
						return
					}

					switch c.MethodName {
					case "findBuildID":
						type methodCall struct {
							Params struct {
								Param struct {
									Value struct {
										String string `xml:"string"`
									} `xml:"value"`
								} `xml:"param"`
							} `xml:"params"`
						}
						var c methodCall
						if err := xml.Unmarshal(bs, &c); err != nil {
							http.Error(w, "Internal Server Error", http.StatusInternalServerError)
							return
						}
						http.ServeFile(w, r, fmt.Sprintf("testdata/fixtures/kojihub/findBuildID/%s.xml", c.Params.Param.Value.String))
					case "getBuild":
						type methodCall struct {
							Params struct {
								Param struct {
									Value struct {
										String string `xml:"string"`
									} `xml:"value"`
								} `xml:"param"`
							} `xml:"params"`
						}
						var c methodCall
						if err := xml.Unmarshal(bs, &c); err != nil {
							http.Error(w, "Internal Server Error", http.StatusInternalServerError)
							return
						}
						http.ServeFile(w, r, fmt.Sprintf("testdata/fixtures/kojihub/getBuild/%s.xml", c.Params.Param.Value.String))
					case "listArchives":
						type methodCall struct {
							Params struct {
								Param struct {
									Value struct {
										Int int `xml:"int"`
									} `xml:"value"`
								} `xml:"param"`
							} `xml:"params"`
						}
						var c methodCall
						if err := xml.Unmarshal(bs, &c); err != nil {
							http.Error(w, "Internal Server Error", http.StatusInternalServerError)
							return
						}
						http.ServeFile(w, r, fmt.Sprintf("testdata/fixtures/kojihub/listArchives/%d.xml", c.Params.Param.Value.Int))
					case "listRPMs":
						type methodCall struct {
							Params struct {
								Param []struct {
									Value struct {
										Int *int `xml:"int"`
									} `xml:"value"`
								} `xml:"param"`
							} `xml:"params"`
						}
						var c methodCall
						if err := xml.Unmarshal(bs, &c); err != nil {
							http.Error(w, "Internal Server Error", http.StatusInternalServerError)
							return
						}

						var buildID, imageID *int
						for i, p := range c.Params.Param {
							switch i {
							case 0:
								buildID = p.Value.Int
							case 2:
								imageID = p.Value.Int
							default:
							}
						}
						id := buildID
						if imageID != nil {
							id = imageID
						}
						if id == nil {
							http.Error(w, "Bad Request", http.StatusBadRequest)
							return
						}

						http.ServeFile(w, r, fmt.Sprintf("testdata/fixtures/kojihub/listRPMs/%d.xml", *id))
					default:
						http.Error(w, "Bad Request", http.StatusBadRequest)
						return
					}
				case strings.HasPrefix(r.URL.Path, "/show_bug.cgi"):
					http.ServeFile(w, r, fmt.Sprintf("testdata/fixtures/bugzilla/%s.xml", r.URL.Query().Get("id")))
				default:
					http.NotFound(w, r)
				}
			}))
			dir := t.TempDir()
			err := api.Fetch(tt.releases,
				api.WithHTTPClient(ts.Client()), api.WithDir(dir), api.WithRetry(tt.retry), api.WithConcurrency(1), api.WithWait(0), api.WithRowsPerPage(2), api.WithAllowEmpty(tt.allowEmpty), api.WithSince(tt.since))
			mu.Lock()
			for p, cw := range cut {
				if cw == nil || !cw.cut {
					t.Errorf("no response under %s was cut off", p)
				}
			}
			// A whole fetch carries no date filter. One since a time carries
			// one filter on every request, the pages after the first too,
			// and asks by each of the three: an update only submitted since,
			// not modified nor pushed yet, comes from that filter alone.
			wantFilters := []string{""}
			if !tt.since.IsZero() {
				wantFilters = []string{"modified_since", "pushed_since", "submitted_since"}
			}
			if got := slices.Sorted(maps.Keys(filters)); !slices.Equal(got, wantFilters) {
				t.Errorf("date filters of the requests for updates. expected: %q, actual: %q", wantFilters, got)
			}
			mu.Unlock()
			switch {
			case err != nil && !tt.hasError:
				t.Error("unexpected error:", err)
			case err == nil && tt.hasError:
				t.Error("expected error has not occurred")
			case err != nil && tt.hasError:
				// error was expected and occurred, test passed
				return
			default:
				if err := utiltest.Diff(filepath.Join("testdata", "golden", cmp.Or(tt.golden, tt.name)), dir); err != nil {
					t.Error("unexpected error:", err)
				}
			}
		})
	}
}

// cutWriter sends the first left bytes of a body and then drops the connection,
// as a reset partway through a response does. cut says whether it did.
type cutWriter struct {
	http.ResponseWriter
	left int
	cut  bool
}

func (w *cutWriter) Write(p []byte) (int, error) {
	if len(p) <= w.left {
		w.left -= len(p)
		return w.ResponseWriter.Write(p)
	}
	_, _ = w.ResponseWriter.Write(p[:w.left])
	_ = http.NewResponseController(w.ResponseWriter).Flush()
	w.cut = true
	panic(http.ErrAbortHandler)
}

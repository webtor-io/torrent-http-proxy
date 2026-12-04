package services

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sirupsen/logrus"
)

// A source edge's 424 to nginx-vod's read is kept like its 404 (url-import
// facts 80, variant B): the session's next request to nginx-vod gets the
// source's own status, X-Link-Error and Retry-After from thp, not nginx-vod's
// 502, which hls.js retries for ~19 min, and a page on another origin may
// read both headers. Through the vod edge the upstream answers 502, as
// nginx-vod answers a refused read; the link-seeder edge is set up as in
// TestMissingSourceOfASourceEdge.
func TestKeptLinkRefusal(t *testing.T) {
	out := logrus.StandardLogger().Out
	logrus.SetOutput(io.Discard)
	t.Cleanup(func() { logrus.SetOutput(out) })

	refuse := func(status int, headers ...string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			for i := 0; i+1 < len(headers); i += 2 {
				w.Header().Set(headers[i], headers[i+1])
			}
			w.WriteHeader(status)
		}
	}
	const both = "X-Link-Error, Retry-After"
	cases := []struct {
		name string
		// source answers the read.
		source     http.HandlerFunc
		read       int
		readExpose string
		// The viewer's request.
		view                              int
		linkError, retryAfter, viewExpose string
		viewHits                          int32
	}{
		{"424 unreachable", refuse(http.StatusFailedDependency, "X-Link-Error", "unreachable", "Retry-After", "30"),
			424, both, 424, "unreachable", "30", both, 0},
		{"404 gone", refuse(http.StatusNotFound, "X-Link-Error", "gone"),
			404, both, 404, "gone", "", both, 0},
		// The seeder's: answered as before this change.
		{"404 bare", http.NotFound,
			404, "", 404, "", "", "", 0},
		{"503 retry-after", refuse(http.StatusServiceUnavailable, "Retry-After", "5"),
			503, both, 502, "", "", "", 1},
		{"206", refuse(http.StatusPartialContent),
			206, "", 502, "", "", "", 1},
		// An upstream's own list is kept, the names it lacks are added.
		{"424 upstream expose", refuse(http.StatusFailedDependency, "X-Link-Error", "unreachable", "Retry-After", "30", "Access-Control-Expose-Headers", "Content-Range, x-link-error"),
			424, "Content-Range, x-link-error, Retry-After", 424, "unreachable", "30", both, 0},
	}
	sources := map[string]http.HandlerFunc{}
	for _, c := range cases {
		sources[c.name] = c.source
	}

	var hits atomic.Int32
	h := newThrottleHarness(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("X-Mod-Type") != "" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		sources[r.Header.Get("X-Session-ID")](w, r)
	})
	withVodEdge(t, h)
	(*h.web.parser.configs)["link-seeder"] = &ServiceConfig{Name: "link-seeder", EndpointsProvider: Environment, IDPrefix: linkTestPrefix}
	t.Setenv("LINK_SEEDER_SERVICE_HOST", os.Getenv("THP_THROTTLE_TEST_SERVICE_HOST"))
	t.Setenv("LINK_SEEDER_SERVICE_PORT", os.Getenv("THP_THROTTLE_TEST_SERVICE_PORT"))
	req := func(session string, external bool, path string) *http.Request {
		r := h.request(t, tierClaims("t-link", session, "2M"), external, "")
		r.URL.Path = path
		return r
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.serve(t, rec, req(c.name, false, "/link/"+linkTestID+"/Sintel/Sintel.mkv"))
			if rec.Code != c.read {
				t.Errorf("read: %d, want %d", rec.Code, c.read)
			}
			if got := rec.Header().Get("Access-Control-Expose-Headers"); got != c.readExpose {
				t.Errorf("read: Access-Control-Expose-Headers %q, want %q", got, c.readExpose)
			}

			before := hits.Load()
			rec = httptest.NewRecorder()
			h.web.newMux().ServeHTTP(rec, req(c.name, true, "/"+linkTestID+"/Sintel/Sintel.mkv~vod/hls/0a/s-1-v1-a1.ts"))
			if rec.Code != c.view {
				t.Errorf("viewer: %d, want %d", rec.Code, c.view)
			}
			if n := hits.Load() - before; n != c.viewHits {
				t.Errorf("viewer: %d upstream requests, want %d", n, c.viewHits)
			}
			for _, hv := range []struct{ name, want string }{
				{"X-Link-Error", c.linkError},
				{"Retry-After", c.retryAfter},
				{"Access-Control-Allow-Origin", "*"},
				{"Access-Control-Expose-Headers", c.viewExpose},
			} {
				if got := strings.Join(rec.Header().Values(hv.name), ","); got != hv.want {
					t.Errorf("viewer: %s %q, want %q", hv.name, got, hv.want)
				}
			}

			// A navigation answered from memory gets the status's page.
			if c.viewHits != 0 {
				return
			}
			nav := req(c.name, true, "/"+linkTestID+"/Sintel/Sintel.mkv~vod/hls/0a/s-1-v1-a1.ts")
			nav.Header.Set("Sec-Fetch-Dest", "document")
			rec = httptest.NewRecorder()
			h.web.newMux().ServeHTTP(rec, nav)
			page := pageNotFound
			if c.view == http.StatusFailedDependency {
				page = pageTemporary
			}
			if rec.Code != c.view || !strings.Contains(rec.Body.String(), page.title) {
				t.Errorf("navigation: %d %q, want %d with %q", rec.Code, rec.Body.String(), c.view, page.title)
			}
		})
	}
}

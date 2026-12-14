package services

import (
	"crypto/sha1"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v4"
	"github.com/sirupsen/logrus"
)

// vaultExportURL is the URL rest-api hands out for a file of a torrent Vault
// holds whole (url-import P3), built as rest-api builds it (origin/main
// 76c98b8): services/url_builder.go:252 puts the decoded path, "/" + ID + "/"
// + the item's PathStr ("/" + its path elements joined by "/", list.go:304),
// into url.URL.Path, :294 appends "~v/" + GetLastName (:343, the last
// element), the export builder appends its mod and sets the query, and
// export.go hands out url.String(), which escapes the path.
func vaultExportURL(id string, elems []string, mod, rawQuery string) string {
	u := url.URL{
		Path:     "/" + id + "/" + strings.Join(elems, "/") + "~v/" + elems[len(elems)-1] + mod,
		RawQuery: rawQuery,
	}
	return u.String()
}

// modHit is what one request to an edge carried.
type modHit struct {
	modType, infoHash, xPath, path, fullPath, sourceURL string
}

// P3 puts ~v/<name> on torrents' export URLs, and thp routes them to
// vault-mod: the viewer's own request, and the reads of the services after it
// (nginx-vod by X-Full-Path, content-transcoder by X-Source-Url). Each reaches
// the mod with the torrent's ID in X-Info-Hash, the file's path in the torrent
// in X-Path and the name after ~v/ as its path, a name holding "%2F" included:
// one element, decoded once, never a directory. thp has no code of its own
// for P3 (contract §5): this pins what Parse and proxyHTTP already do, and
// covers the check the contract asks for before P3-3 (§6). What the ingress
// does to the path before thp is not in it.
func TestVaultModTorrentExportPaths(t *testing.T) {
	out := logrus.StandardLogger().Out
	logrus.SetOutput(io.Discard)
	t.Cleanup(func() { logrus.SetOutput(out) })

	// A torrent: 40 lower-case hex, neither the links class nor an upload.
	const id = "0123456789abcdef0123456789abcdef01234567"

	var mu sync.Mutex
	var hits []modHit
	record := func(r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		hits = append(hits, modHit{
			modType:   r.Header.Get("X-Mod-Type"),
			infoHash:  r.Header.Get("X-Info-Hash"),
			xPath:     r.Header.Get("X-Path"),
			path:      r.URL.Path,
			fullPath:  r.Header.Get("X-Full-Path"),
			sourceURL: r.Header.Get("X-Source-Url"),
		})
	}
	take := func(t *testing.T) []modHit {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		h := hits
		hits = nil
		return h
	}
	// vault-mod answers with the copy, without a Content-Disposition, as
	// s3-cache does behind the mod's 302.
	mod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", "video/x-matroska")
		_, _ = io.WriteString(w, "copy")
	}))
	t.Cleanup(mod.Close)
	modURL, err := url.Parse(mod.URL)
	if err != nil {
		t.Fatal(err)
	}
	// The harness's upstream is the seeder, nginx-vod and content-transcoder.
	h := newThrottleHarness(t, func(w http.ResponseWriter, r *http.Request) {
		record(r)
		_, _ = io.WriteString(w, "#EXTM3U\n")
	})
	withVodEdge(t, h)
	cfg := *h.web.parser.configs
	cfg["v"] = &ServiceConfig{Name: "vault-mod", EndpointsProvider: Environment}
	t.Setenv("VAULT_MOD_SERVICE_HOST", modURL.Hostname())
	t.Setenv("VAULT_MOD_SERVICE_PORT", modURL.Port())
	cfg["hls"] = &ServiceConfig{Name: "content-transcoder", EndpointsProvider: Environment}
	t.Setenv("CONTENT_TRANSCODER_SERVICE_HOST", os.Getenv("THP_THROTTLE_TEST_SERVICE_HOST"))
	t.Setenv("CONTENT_TRANSCODER_SERVICE_PORT", os.Getenv("THP_THROTTLE_TEST_SERVICE_PORT"))

	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"role": "free"}).SignedString([]byte(h.secret))
	if err != nil {
		t.Fatal(err)
	}
	// rest-api's query, url.Values.Encode: keys sorted.
	query := "api-key=k&token=" + tok

	// serve sends target, a request line's target, through thp's mux, as the
	// viewer (through the ingress) or as a service of the chain.
	serve := func(t *testing.T, target string, viewer bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, target, nil)
		if viewer {
			r.Header.Set("X-Forwarded-For", "203.0.113.7")
		} else {
			r.RemoteAddr = harnessCallerIP + ":41234"
		}
		rec := httptest.NewRecorder()
		h.web.newMux().ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", target, rec.Code)
		}
		return rec
	}
	// one is the single request target got, at the edge of modType.
	one := func(t *testing.T, target, modType string) modHit {
		t.Helper()
		got := take(t)
		if len(got) != 1 || got[0].modType != modType {
			t.Fatalf("GET %s reached %+v, want one request to the %q edge", target, got, modType)
		}
		return got[0]
	}

	for _, c := range []struct {
		name  string
		elems []string // the file's path in the torrent
		wire  string   // the path rest-api's URL carries
	}{
		{"single file", []string{"c.mkv"},
			"/" + id + "/c.mkv~v/c.mkv"},
		{"in a directory", []string{"a", "b", "c.mkv"},
			"/" + id + "/a/b/c.mkv~v/c.mkv"},
		// A name holding the three characters "%2F": url.URL.String()
		// escapes the "%", so the escaped slash is never on the wire as one.
		{"%2F in the name", []string{"a", "b", "x%2Fy.mkv"},
			"/" + id + "/a/b/x%252Fy.mkv~v/x%252Fy.mkv"},
		{"# and ? in the name", []string{"a", "d #1?.mkv"},
			"/" + id + "/a/d%20%231%3F.mkv~v/d%20%231%3F.mkv"},
	} {
		t.Run(c.name, func(t *testing.T) {
			name := c.elems[len(c.elems)-1]
			pathStr := "/" + strings.Join(c.elems, "/")
			want := modHit{modType: "v", infoHash: id, xPath: pathStr, path: "/" + name}
			atMod := func(t *testing.T, target string) {
				t.Helper()
				got := one(t, target, "v")
				got.fullPath, got.sourceURL = "", ""
				if got != want {
					t.Errorf("GET %s reached vault-mod with %+v, want %+v", target, got, want)
				}
			}

			download := vaultExportURL(id, c.elems, "", "api-key=k&download=true&token="+tok)
			if got := strings.SplitN(download, "?", 2)[0]; got != c.wire {
				t.Fatalf("export path %q, want %q: the URL is not the one rest-api builds", got, c.wire)
			}
			rec := serve(t, download, true)
			atMod(t, download)
			if _, p, err := mime.ParseMediaType(rec.Header().Get("Content-Disposition")); err != nil || p["filename"] != name {
				t.Errorf("Content-Disposition %q, want an attachment named %q", rec.Header().Get("Content-Disposition"), name)
			}

			// Stream: rest-api picks ~vod or ~hls by the extension
			// (content_info.go shouldTranscode); thp does not read it, so
			// every file goes both ways. Both services see the path with
			// ~v and read it back through thp.
			itemID := fmt.Sprintf("%x", sha1.Sum([]byte(pathStr)))
			vod := vaultExportURL(id, c.elems, "~vod/hls/"+fmt.Sprintf("%x", sha1.Sum([]byte(id+itemID)))+"/index.m3u8", query)
			serve(t, vod, true)
			got := one(t, vod, "vod")
			// nginx-vod: proxy_pass http://remote$http_x_full_path$is_args$args.
			serve(t, got.fullPath+"?"+query, false)
			atMod(t, got.fullPath)

			hls := vaultExportURL(id, c.elems, "~hls/index.m3u8", query)
			serve(t, hls, true)
			got = one(t, hls, "hls")
			serve(t, got.sourceURL, false)
			atMod(t, got.sourceURL)
		})
	}
}

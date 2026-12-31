package services

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/golang-jwt/jwt/v4"
	"github.com/sirupsen/logrus"
)

// net/http sends no request whose header holds a control byte, and a torrent's
// file may have one in its name. Such a file is served: the headers carry its
// path with those bytes escaped, the request itself names the file as it is.
// Any other path goes out as it always did.
func TestControlBytesInPath(t *testing.T) {
	out := logrus.StandardLogger().Out
	logrus.SetOutput(io.Discard)
	t.Cleanup(func() { logrus.SetOutput(out) })

	const id = "0123456789abcdef0123456789abcdef01234567"
	var got []*http.Request
	h := newThrottleHarness(t, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r)
		_, _ = io.WriteString(w, "body")
	})
	cfg := *h.web.parser.configs
	for mod, svc := range map[string]string{"hls": "CONTENT_TRANSCODER", "arch": "TORRENT_ARCHIVER", "v": "VAULT_MOD"} {
		name := map[string]string{"hls": "content-transcoder", "arch": "torrent-archiver", "v": "vault-mod"}[mod]
		cfg[mod] = &ServiceConfig{Name: name, EndpointsProvider: Environment}
		t.Setenv(svc+"_SERVICE_HOST", os.Getenv("THP_THROTTLE_TEST_SERVICE_HOST"))
		t.Setenv(svc+"_SERVICE_PORT", os.Getenv("THP_THROTTLE_TEST_SERVICE_PORT"))
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"role": "free"}).SignedString([]byte(h.secret))
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name, path, mod string // path: the file's or directory's, decoded
		code            int
		xPath, xOrigin  string
	}{
		{"DEL", "/T/a\x7fb.flac", "", 200, "/T/a%7Fb.flac", "/T/a%7Fb.flac"},
		{"newline", "/T/a\nb.flac", "", 200, "/T/a%0Ab.flac", "/T/a%0Ab.flac"},
		{"NUL, ESC and CR", "/T/\x00\x1b\r.flac", "", 200, "/T/%00%1B%0D.flac", "/T/%00%1B%0D.flac"},
		{"to a service", "/T/a\x7fb.mkv", "~hls/index.m3u8", 200, "/T/a%7Fb.mkv", "/T/a%7Fb.mkv"},
		{"to vault-mod", "/T/a\x7fb.mkv", "~v/a.mkv", 200, "/T/a%7Fb.mkv", "/T/a%7Fb.mkv"},
		{"through a mod", "/T/a\x7fb.mkv", "~v~hls/index.m3u8", 200, "/T/a%7Fb.mkv~v", "/T/a%7Fb.mkv"},
		{"a tab is sent", "/T/a\tb.flac", "", 200, "/T/a\tb.flac", "/T/a\tb.flac"},
		{"other bytes as they are", "/T/ж%7F #?é\xff.flac", "", 200, "/T/ж%7F #?é\xff.flac", "/T/ж%7F #?é\xff.flac"},
		{"archive", "/T/ж", "~v~arch/T.zip", 200, "/T/ж~v", "/T/ж"},
		// The archiver packs the directory X-Origin-Path names, and answers
		// an escaped one, which names none, with an empty archive.
		{"archive of such a directory", "/T/a\x7fb", "~arch/T.zip", 502, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got = nil
			u := url.URL{Path: "/" + id + c.path + c.mod, RawQuery: "api-key=k&token=" + tok}
			r := httptest.NewRequest(http.MethodGet, u.String(), nil)
			r.Header.Set("X-Forwarded-For", "203.0.113.7")
			rec := httptest.NewRecorder()
			h.web.newMux().ServeHTTP(rec, r)
			if rec.Code != c.code {
				t.Fatalf("status %d, want %d", rec.Code, c.code)
			}
			if c.code != 200 {
				if len(got) != 0 {
					t.Fatalf("the service got %q", got[0].Header.Get("X-Origin-Path"))
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("%d requests reached the service, want 1", len(got))
			}
			up := got[0]
			if p, o := up.Header.Get("X-Path"), up.Header.Get("X-Origin-Path"); p != c.xPath || o != c.xOrigin {
				t.Errorf("X-Path %q, X-Origin-Path %q, want %q, %q", p, o, c.xPath, c.xOrigin)
			}
			if c.mod == "" && up.URL.Path != c.path {
				t.Errorf("the service was asked for %q, want %q", up.URL.Path, c.path)
			}
			src, err := url.Parse(up.Header.Get("X-Source-Url"))
			if err != nil {
				t.Fatal(err)
			}
			if want := "/" + id + c.path; src.Path != want && src.Path != want+"~v" {
				t.Errorf("X-Source-Url names %q, want %q", src.Path, want)
			}
		})
	}
}

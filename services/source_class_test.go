package services

import (
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/urfave/cli"
)

// The link class as the links plan mints it: its prefix and an ID of it.
const (
	linkTestPrefix = "a71016d62482"
	linkTestID     = linkTestPrefix + "0123456789abcdef0123456789ab"
)

// prodEdges is HF/values/torrent-http-proxy/services.yaml as of 2026-12-01;
// linkEdge is the edge the links plan adds (its tasks 2.5b and 2.17).
const (
	prodEdges = `default: {name: torrent-web-seeder, distribution: NodeHash, preferLocalNode: true}
vod: {name: nginx-vod, distribution: NodeHash, preferLocalNode: true}
arch: {name: torrent-archiver, distribution: NodeHash, preferLocalNode: true}
hls: {name: content-transcoder, distribution: NodeHash, preferLocalNode: true}
vtt: {name: srt2vtt}
ext: {name: external-proxy}
cp: {name: content-prober}
vi: {name: video-info}
tr: {name: subtitle-translate}
`
	linkEdge = "link-seeder: {name: link-seeder, distribution: NodeHash, preferLocalNode: true, idPrefix: a71016d62482}\n"
)

// loadConfig loads yml through --config, as run() does.
func loadConfig(t *testing.T, yml string) (*ServicesConfig, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	var cfg *ServicesConfig
	var lerr error
	app := cli.NewApp()
	app.Flags = RegisterServicesConfigFlags(nil)
	app.Action = func(c *cli.Context) error {
		cfg, lerr = LoadServicesConfigFromYAML(c)
		return nil
	}
	if err := app.Run([]string{"thp", "--config", path}); err != nil {
		t.Fatal(err)
	}
	return cfg, lerr
}

// One Info line names every source edge: what an operator checks on every
// pod before the links door opens (§5.1).
func TestServicesConfigSourceEdges(t *testing.T) {
	for _, c := range []struct{ name, yml, line string }{
		{"prod as it is", prodEdges, "source edges: default → torrent-web-seeder"},
		{"with the link edge", prodEdges + linkEdge, "source edges: default → torrent-web-seeder; a71016d62482 → link-seeder"},
	} {
		t.Run(c.name, func(t *testing.T) {
			hook := logtest.NewGlobal()
			t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })
			if _, err := loadConfig(t, c.yml); err != nil {
				t.Fatal(err)
			}
			var lines []string
			for _, e := range hook.AllEntries() {
				if e.Level == logrus.InfoLevel && strings.HasPrefix(e.Message, "source edges:") {
					lines = append(lines, e.Message)
				}
			}
			if len(lines) != 1 || lines[0] != c.line {
				t.Errorf("startup lines %q, want exactly %q", lines, c.line)
			}
		})
	}
}

// A 40-hex lower-case ID under an edge's idPrefix goes to that edge; nothing
// else does. The edge is no mod.
func TestServicesConfigSourceFor(t *testing.T) {
	cfg, err := loadConfig(t, prodEdges+linkEdge)
	if err != nil {
		t.Fatal(err)
	}
	if p := (*cfg)["link-seeder"].IDPrefix; p != linkTestPrefix {
		t.Fatalf("idPrefix read as %q", p)
	}
	for id, want := range map[string]string{
		linkTestID:                  "link-seeder",
		harnessHash:                 "default",
		uploadKind0:                 "default",
		linkTestPrefix:              "default", // the prefix alone is no ID
		linkTestID[:39]:             "default",
		strings.ToUpper(linkTestID): "default", // Parse lower-cases the hash first, so this is the only spelling SourceFor sees
	} {
		if got := cfg.SourceFor(id); got != want {
			t.Errorf("SourceFor(%s) = %q, want %q", id, got, want)
		}
	}
	if mods := cfg.GetMods(); slices.Contains(mods, "link-seeder") || !slices.Contains(mods, "vod") {
		t.Errorf("mods %v: want vod and no link-seeder", mods)
	}
}

// Each row breaks one rule and must name it: the pod does not start.
func TestServicesConfigRefused(t *testing.T) {
	for _, c := range []struct{ name, yml, want string }{
		{"no default", "vod: {name: nginx-vod}\n", "no default edge"},
		{"11 hex", prodEdges + "link-seeder: {name: link-seeder, idPrefix: a71016d6248}\n", "is not 12 lower-case hex"},
		{"upper case", prodEdges + "link-seeder: {name: link-seeder, idPrefix: A71016D62482}\n", "is not 12 lower-case hex"},
		{"not hex", prodEdges + "link-seeder: {name: link-seeder, idPrefix: a71016d6248z}\n", "is not 12 lower-case hex"},
		{"idPrefix on default", "default: {name: torrent-web-seeder, idPrefix: a71016d62482}\n", "cannot be the default"},
		{"key link", prodEdges + "link: {name: link-seeder, idPrefix: a71016d62482}\n", "is a path namespace"},
		{"key torrent", prodEdges + "torrent: {name: torrent-web-seeder}\n", "is a path namespace"},
		{"key upload", prodEdges + "upload: {name: torrent-web-seeder}\n", "is a path namespace"},
		{"one prefix, two edges", prodEdges + linkEdge + "link-two: {name: link-two, idPrefix: a71016d62482}\n", "overlap"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(t, c.yml); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want an error with %q", err, c.want)
			}
		})
	}
}

// classConfig is the edges Parse decides between, the link edge included.
func classConfig() *ServicesConfig {
	return &ServicesConfig{
		"default":     {Name: "torrent-web-seeder"},
		"hls":         {Name: "content-transcoder"},
		"vtt":         {Name: "srt2vtt"},
		"ext":         {Name: "external-proxy"},
		"link-seeder": {Name: "link-seeder", IDPrefix: linkTestPrefix},
	}
}

func parseRaw(t *testing.T, cfg *ServicesConfig, raw string) (*Source, error) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return NewURLParser(cfg).Parse(u)
}

// /link/, /torrent/ and /upload/ before an ID are synonyms of the bare ID:
// the same Source, so the same X-Source-Url, X-Info-Hash and X-Full-Path
// (web.go:652-667). The ID's class picks the edge, not the namespace.
func TestParseNamespacesAreSynonyms(t *testing.T) {
	for _, c := range []struct{ ns, legacy, id, typ, path string }{
		{"/torrent/" + harnessHash + "/a.mkv~hls/index.m3u8", "/" + harnessHash + "/a.mkv~hls/index.m3u8", harnessHash, "default", "/a.mkv"},
		{"/link/" + harnessHash + "/a.mkv", "/" + harnessHash + "/a.mkv", harnessHash, "default", "/a.mkv"},
		{"/link/" + linkTestID + "/b.mp4?token=T&api-key=k", "/" + linkTestID + "/b.mp4?token=T&api-key=k", linkTestID, "link-seeder", "/b.mp4"},
		{"/link/" + linkTestID, "/" + linkTestID, linkTestID, "link-seeder", "/"},
		{"/upload/" + uploadKind0 + "/f", "/" + uploadKind0 + "/f", uploadKind0, "default", "/f"},
	} {
		want, err := parseRaw(t, classConfig(), c.legacy)
		if err != nil {
			t.Fatalf("%s: %v", c.legacy, err)
		}
		if want.Type != c.typ || want.Name != (*classConfig())[c.typ].Name || want.InfoHash != c.id || want.Path != c.path {
			t.Errorf("%s: %+v, want type %s, info hash %s, path %s", c.legacy, want, c.typ, c.id, c.path)
		}
		got, err := parseRaw(t, classConfig(), c.ns)
		if err != nil {
			t.Errorf("%s: %v", c.ns, err)
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.ns, got, want)
		}
	}
}

// Under a namespace only a 40-hex lower-case ID; a class ID is lower case in
// either form; a source edge's key is no first segment. Each is the client's
// 400 "Wrong hash", as /link is today.
func TestParseRefusesAnythingButAnIDUnderANamespace(t *testing.T) {
	for _, raw := range []string{
		"/link", "/link/", "/link//f", "/link/abcde12345/x", "/link/ext/x",
		"/link/" + strings.ToUpper(linkTestID) + "/f",
		"/torrent/" + strings.ToUpper(harnessHash) + "/f",
		"/upload/" + uploadKind0[:39] + "/f",
		"/" + strings.ToUpper(linkTestID) + "/f",
		"/link-seeder/" + linkTestID + "/f",
	} {
		if src, err := parseRaw(t, classConfig(), raw); err == nil || !strings.Contains(err.Error(), "Wrong hash") {
			t.Errorf("%s: got %+v, %v; want Wrong hash", raw, src, err)
		}
	}
}

// Everything without a namespace and a class ID parses as before.
func TestParseLegacyAsBefore(t *testing.T) {
	noEdge := classConfig()
	delete(*noEdge, "link-seeder")
	for _, c := range []struct {
		name                    string
		cfg                     *ServicesConfig
		raw, typ, id, path, mod string
	}{
		{"upper-case torrent hash", classConfig(), "/" + strings.ToUpper(harnessHash) + "/a.mkv", "default", strings.ToUpper(harnessHash), "/a.mkv", ""},
		{"class prefix without an ID", classConfig(), "/" + linkTestPrefix + "/f", "default", linkTestPrefix, "/f", ""},
		{"class ID, no edge for it", noEdge, "/" + linkTestID + "/b.mp4", "default", linkTestID, "/b.mp4", ""},
		{"/ext/ first segment", classConfig(), "/ext/remote/a.srt", "ext", "ext", "/remote/a.srt", ""},
		{"/vtt/ first segment", classConfig(), "/vtt/" + harnessHash + "/a.srt", "vtt", "vtt", "/" + harnessHash + "/a.srt", ""},
		{"a source edge's key is a file name", classConfig(), "/" + harnessHash + "/a.mkv~link-seeder", "default", harnessHash, "/a.mkv~link-seeder", ""},
		{"a mod on a link", classConfig(), "/" + linkTestID + "/b.mp4~hls/index.m3u8", "link-seeder", linkTestID, "/b.mp4", "hls"},
	} {
		src, err := parseRaw(t, c.cfg, c.raw)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		mod := ""
		if src.Mod != nil {
			mod = src.Mod.Type
		}
		if src.Type != c.typ || src.InfoHash != c.id || src.Path != c.path || mod != c.mod {
			t.Errorf("%s: %+v (mod %q), want type %s, info hash %s, path %s, mod %q", c.name, src, mod, c.typ, c.id, c.path, c.mod)
		}
	}
}

func TestServicesConfigIsSource(t *testing.T) {
	cfg := classConfig()
	for typ, want := range map[string]bool{"default": true, "link-seeder": true, "hls": false, "ext": false, "nope": false} {
		if got := cfg.IsSource(typ); got != want {
			t.Errorf("IsSource(%q) = %v, want %v", typ, got, want)
		}
	}
}

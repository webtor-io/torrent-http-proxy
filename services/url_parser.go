package services

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pkg/errors"
)

// modExtraRe bounds the mod "extra" argument (the part after `:` in
// ~tr:pt): up to 32 chars of a conservative allowlist. It arrives straight
// from the client-controlled URL path and is forwarded as the X-Mod-Extra
// header and, downstream, logged and interpreted (e.g. subtitle-translate
// reads a language code from it) — so it's validated here rather than
// relying solely on each downstream service to do it.
var modExtraRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{0,32}$`)

// Mod struct represents modification of source file.
type Mod struct {
	Type  string `json:"type"`
	Path  string `json:"path"`
	Extra string `json:"extra"`
	Name  string `json:"name"`
}

// Source struct represents torrent file source.
// Source may have additional modification.
type Source struct {
	Type       string `json:"type"`
	Name       string `json:"name"`
	InfoHash   string `json:"info_hash"`
	Path       string `json:"path"`
	OriginPath string `json:"origin_path"`
	Token      string `json:"token"`
	ApiKey     string `json:"api_key"`
	Query      string `json:"query"`
	Mod        *Mod
	// Internal marks a request that came from inside the cluster (no
	// X-Forwarded-For): a service fetching on a viewer's behalf, not the
	// viewer's own client. Locality tricks that assume the caller sits on
	// the node it was sent to do not apply to it. Routing only: whether the
	// request is limited and accounted to the viewer is the connection's
	// peer (InternalCallers), and nginx-vod, internal there, forwards the
	// viewer's X-Forwarded-For.
	Internal bool `json:"-"`
}

func (s *Source) GetKey() string {
	key := s.InfoHash + s.Type
	if s.Mod != nil {
		key = key + s.Path + s.Mod.Type + s.Mod.Extra
	}
	return key
}

func (s *Source) GetEdgeType() string {
	if s.Mod != nil {
		return s.Mod.Type
	}
	return s.Type
}

// addressesTorrent reports whether the request names a torrent's content,
// the scope of a token's hash claim and of its rules. An /ext/<url> source
// names a URL external-proxy fetches (a subtitle the viewer uploaded, an
// embed's poster or track), and its InfoHash is "ext". Every other source is
// taken to name a torrent: ~ext on a torrent's file is the torrent's. A first
// segment that is another service's name (/vtt/...) is the InfoHash itself,
// so a bound token is refused there whatever follows, its own hash included.
func (s *Source) addressesTorrent() bool {
	return s.Type != "ext"
}

func (s *Source) GetEdgeName() string {
	if s.Mod != nil {
		return s.Mod.Name
	}
	return s.Name
}

func checkHash(hash string) bool {
	match, _ := regexp.MatchString("[0-9a-f]{5,40}", hash)
	return match
}

func (s *URLParser) extractMod(path string) (string, *Mod, error) {
	if !strings.Contains(path, "~") {
		return path, nil, nil
	}
	index := len(path)
	exist := false
	var p []string
	e := ""
	name := ""
	newPath := ""
	t := ""
	for {
		index = strings.LastIndex(path[:index], "~")
		if index == -1 {
			break
		}
		first := path[:index]
		last := path[index+1:]
		newPath = first
		p = strings.SplitN(last, "/", 2)
		t = p[0]
		ee := strings.SplitN(t, ":", 2)
		if len(ee) > 1 {
			e = ee[1]
			t = ee[0]
		}
		// if t == "" {
		// 	return "", nil, errors.New("Empty mod name")
		// }
		for _, v := range s.configs.GetMods() {
			if t == v {
				exist = true
				name = s.configs.GetMod(v).Name
				break
			}
		}
		if exist {
			break
		}
	}
	if !exist {
		return path, nil, nil
	}
	if !modExtraRe.MatchString(e) {
		return path, nil, errors.Errorf("invalid mod extra=%q", e)
	}
	modPath := "/"
	if len(p) > 1 {
		modPath += p[1]
	}
	modPath = filepath.Clean(modPath)
	m := &Mod{
		Type:  t,
		Path:  modPath,
		Extra: e,
		Name:  name,
	}
	return newPath, m, nil
}

type URLParser struct {
	configs *ServicesConfig
}

func NewURLParser(c *ServicesConfig) *URLParser {
	return &URLParser{
		configs: c,
	}
}

// Parse extracts information about source and additional modifiacation of it
func (s *URLParser) Parse(url *url.URL) (*Source, error) {
	urlPath := url.Path
	if urlPath == "" {
		return nil, errors.New("Empty url")
	}
	p := strings.SplitN(urlPath[1:], "/", 2)
	if p[0] == "" {
		return nil, errors.New("Empty hash")
	}
	// /link/, /torrent/ and /upload/ name the ID that follows; the ID's class,
	// not the namespace, picks the edge, so both forms are one Source.
	ns := len(p) == 2 && (p[0] == "link" || p[0] == "torrent" || p[0] == "upload")
	if ns {
		p = strings.SplitN(p[1], "/", 2)
	}
	hash := p[0]
	lower := strings.ToLower(hash)
	if ns && !(isInfoHash(hash) && hash == lower) {
		return nil, errors.Errorf("Wrong hash=%s", hash)
	}
	sourceType := s.configs.SourceFor(lower)
	if sourceType != "default" && hash != lower {
		return nil, errors.Errorf("Wrong hash=%s", hash)
	}
	if sourceType == "default" {
		for _, v := range s.configs.GetMods() {
			if hash == v {
				sourceType = v
				break
			}
		}
	}
	sourceName := s.configs.GetMod(sourceType).Name
	if sourceType == "default" && !checkHash(hash) {
		return nil, errors.New(fmt.Sprintf("Wrong hash=%s", hash))
	}
	path := "/"
	if len(p) > 1 {
		path += p[1]
	}
	// path = filepath.Clean(path)
	newPath, mod, err := s.extractMod(path)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to extract mod from path=%s", path)
	}
	originPath := newPath
	var tempMod *Mod
	for {
		originPath, tempMod, err = s.extractMod(originPath)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to extract mod from path=%s", path)
		}
		if tempMod == nil {
			break
		}
	}
	ss := &Source{
		InfoHash:   hash,
		Path:       newPath,
		OriginPath: originPath,
		Token:      url.Query().Get("token"),
		ApiKey:     url.Query().Get("api-key"),
		Query:      url.RawQuery,
		Type:       sourceType,
		Name:       sourceName,
		Mod:        mod,
	}
	return ss, nil
}

package services

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	"gopkg.in/yaml.v3"
)

const (
	configFlag = "config"
)

type Distribution string

const (
	Hash     Distribution = "Hash"
	NodeHash Distribution = "NodeHash"
)

type EndpointsProvider string

const (
	Kubernetes  EndpointsProvider = "Kubernetes"
	Environment EndpointsProvider = "Environment"
)

func RegisterServicesConfigFlags(flags []cli.Flag) []cli.Flag {
	return append(flags, &cli.StringFlag{
		Name:     configFlag,
		Usage:    "Path to the services configuration YAML file",
		EnvVar:   "CONFIG_PATH",
		Required: true,
	})
}

type ServiceConfig struct {
	Name              string            `yaml:"name"`
	Distribution      Distribution      `yaml:"distribution"`
	EndpointsProvider EndpointsProvider `yaml:"endpointsProvider"`
	PreferLocalNode   bool              `yaml:"preferLocalNode"`
	Headers           map[string]string `yaml:"headers"`
	// IDPrefix makes the edge the source of the ID class this prefix starts:
	// 12 lower-case hex digits. Such an edge is no mod and no first segment.
	IDPrefix string `yaml:"idPrefix"`
}

type ServicesConfig map[string]*ServiceConfig

func (s ServicesConfig) GetMods() []string {
	var res []string
	for k, v := range map[string]*ServiceConfig(s) {
		if k != "default" && v.IDPrefix == "" {
			res = append(res, k)
		}
	}
	return res
}

func (s ServicesConfig) GetMod(name string) *ServiceConfig {
	return map[string]*ServiceConfig(s)[name]
}

func (s ServicesConfig) GetDefault() *ServiceConfig {
	for k, v := range map[string]*ServiceConfig(s) {
		if k == "default" {
			return v
		}
	}
	return nil
}

// SourceFor is the key of the edge that serves id: the one whose IDPrefix
// starts it, when id is 40 hex digits; "default" otherwise. Only the prefix
// match is case-sensitive (IDPrefix is lower case), so the caller passes the
// ID lower-cased, as Parse does.
func (s ServicesConfig) SourceFor(id string) string {
	if !isInfoHash(id) {
		return "default"
	}
	for k, v := range s {
		if v.IDPrefix != "" && strings.HasPrefix(id, v.IDPrefix) {
			return k
		}
	}
	return "default"
}

// IsSource reports whether the edge serves torrent content itself: the
// seeder's ("default") or one picked by an ID class (IDPrefix).
func (s ServicesConfig) IsSource(edgeType string) bool {
	return edgeType == "default" || (s[edgeType] != nil && s[edgeType].IDPrefix != "")
}

func isLowerHex12(p string) bool {
	if len(p) != 12 {
		return false
	}
	for _, c := range p {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// validate refuses a config whose source edges would route wrongly; keys are
// walked sorted so the error text is stable.
func (s ServicesConfig) validate() error {
	if s["default"] == nil {
		return errors.New("services config: no default edge")
	}
	keys := make([]string, 0, len(s))
	for k := range s {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var prefixed []string
	for _, k := range keys {
		switch k {
		case "link", "torrent", "upload":
			return errors.Errorf("services config: %s: the key is a path namespace (link, torrent, upload)", k)
		}
		p := s[k].IDPrefix
		if p == "" {
			continue
		}
		if k == "default" {
			return errors.New("services config: default: an idPrefix edge cannot be the default")
		}
		if !isLowerHex12(p) {
			return errors.Errorf("services config: %s: idPrefix %q is not 12 lower-case hex digits", k, p)
		}
		for _, o := range prefixed {
			if strings.HasPrefix(p, s[o].IDPrefix) || strings.HasPrefix(s[o].IDPrefix, p) {
				return errors.Errorf("services config: %s and %s: idPrefix %q and %q overlap", o, k, s[o].IDPrefix, p)
			}
		}
		prefixed = append(prefixed, k)
	}
	return nil
}

// sourceEdges names every source edge for the startup line.
func (s ServicesConfig) sourceEdges() string {
	var ps []string
	for _, v := range s {
		if v.IDPrefix != "" {
			ps = append(ps, v.IDPrefix)
		}
	}
	sort.Strings(ps)
	res := "default → " + s["default"].Name
	for _, p := range ps {
		for _, v := range s {
			if v.IDPrefix == p {
				res += fmt.Sprintf("; %s → %s", p, v.Name)
			}
		}
	}
	return res
}

func LoadServicesConfigFromYAML(c *cli.Context) (*ServicesConfig, error) {
	filename := c.String(configFlag)
	if filename == "" {
		return nil, errors.New("no config file provided")
	}
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	s := &ServicesConfig{}
	if err := yaml.Unmarshal(data, s); err != nil {
		return nil, err
	}
	for _, cfg := range *s {
		if cfg.Distribution == "" {
			cfg.Distribution = Hash
		}
		if cfg.EndpointsProvider == "" {
			cfg.EndpointsProvider = Kubernetes
		}
	}
	if err := s.validate(); err != nil {
		return nil, err
	}
	log.Info("source edges: " + s.sourceEdges())
	return s, nil
}

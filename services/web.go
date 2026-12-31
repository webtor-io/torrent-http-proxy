package services

import (
	"context"
	"fmt"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"

	"github.com/pkg/errors"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
	"github.com/webtor-io/lazymap"
	"golang.org/x/sys/unix"
)

type SourceType string

const (
	Internal SourceType = "internal"
	External SourceType = "external"
)

type Web struct {
	host             string
	port             int
	ln               net.Listener
	r                *Resolver
	pr               *HTTPProxy
	parser           *URLParser
	bucket           *HybridBucketPool
	clickHouse       *ClickHouse
	baseURL          string
	claims           *Claims
	ah               *AccessHistory
	bandwidthLimit   bool
	sl               *SessionLimiter
	enforceSessionIP bool
	stats            *SessionStats
	// callers tells a service of ours fetching on a viewer's behalf from
	// everyone else by the connection's peer: only the rest is limited and
	// accounted to the viewer. nil knows none: everything is external.
	callers *InternalCallers
	// missing holds the sources a service of ours was just told by a source
	// edge are not there (404) or cannot be read now (424), per session: see
	// missingKey.
	missing *lazymap.LazyMap[keptRefusal]
	// gate passes a private torrent's requests only on a token bound to its
	// hash with a uid. nil is off: REST_API_SERVICE_HOST is not set.
	gate *PrivateGate
	// gs drains in-flight requests on Close, up to the shutdown timeout
	// (WEB_SHUTDOWN_TIMEOUT), instead of dropping them with the listener.
	gs *cs.GracefulServer
	// closing is closed first thing in Close: responses that never end on
	// their own (session-stats streams, the seeder's ?stats streams) end on
	// it instead of holding up the drain.
	closing   chan struct{}
	closeOnce sync.Once
}

const (
	webHostFlag              = "host"
	webPortFlag              = "port"
	torrentHTTPProxyHostFlag = "torrent-http-proxy-host"
	torrentHTTPProxyPortFlag = "torrent-http-proxy-port"
	useBandwidthLimitFlag    = "use-bandwidth-limit"
	enforceSessionIPFlag     = "enforce-session-ip"
)

// A 2xx response enters webtor_http_proxy_throttle_ratio only when it is at
// least throttleRatioMinBytes and at least throttleRatioMinRateSeconds' worth
// of the token's rate. A session's bucket holds one second of the rate
// (capacity == rate), and a Redis-backed one keeps up to another second
// prefetched locally, so up to ~2 s of the rate leaves without any wait:
// ~12 MiB at 50M, most HLS segments. Such a response reads ratio ≈ 0 whether
// the upstream was slow or fast, which says nothing about tier vs upstream.
// Four seconds leaves at least half of a tier-bound response to the limiter.
// The byte floor keeps manifests, subtitles and probes out at rates under 2M.
const (
	throttleRatioMinBytes       = 1 << 20
	throttleRatioMinRateSeconds = 4
)

var (
	promHTTPProxyRequestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "webtor_http_proxy_request_duration_seconds",
		Help: "HTTP Proxy request duration in seconds",
	}, []string{"source", "role", "name", "status"})
	promHTTPProxyRequestTTFB = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "webtor_http_proxy_request_ttfb_seconds",
		Help: "HTTP Proxy request ttfb in seconds",
	}, []string{"source", "role", "name", "status"})
	promHTTPProxyRequestSize = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "webtor_http_proxy_request_size_bytes",
		Help: "HTTP Proxy request size bytes",
	}, []string{"domain", "role", "source", "name", "status"})
	promHTTPProxyRequestCurrent = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "webtor_http_proxy_request_current",
		Help: "HTTP Proxy request current",
	}, []string{"source", "role", "name"})
	promHTTPProxyRequestTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "webtor_http_proxy_request_total",
		Help: "HTTP Proxy dial total",
	}, []string{"source", "role", "name", "status"})
	// The three throttle counters cover one population: responses a limiter
	// was installed on, minus event streams. Per response, wait and
	// downstream are parts of duration, so wait/duration and
	// downstream/duration are time-weighted shares of that population;
	// request_duration_seconds_sum also holds limiter-less requests and SSE.
	// Labels match webtor_http_proxy_request_duration_seconds minus status.
	promHTTPProxyThrottleWait = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "webtor_http_proxy_throttle_wait_seconds_total",
		Help: "HTTP Proxy time throttled responses spent blocked in the bandwidth limiter in seconds",
	}, []string{"source", "role", "name"})
	promHTTPProxyThrottledDuration = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "webtor_http_proxy_throttled_request_duration_seconds_total",
		Help: "HTTP Proxy duration of throttled responses in seconds",
	}, []string{"source", "role", "name"})
	promHTTPProxyThrottledDownstream = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "webtor_http_proxy_throttled_request_downstream_seconds_total",
		Help: "HTTP Proxy time throttled responses spent blocked writing downstream in seconds",
	}, []string{"source", "role", "name"})
	promHTTPProxyThrottleRatio = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "webtor_http_proxy_throttle_ratio",
		Help:    "HTTP Proxy share of response duration spent blocked in the bandwidth limiter (2xx of at least 1 MiB and 4 s of the rate)",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 0.75, 0.9, 0.95, 0.99},
	}, []string{"role", "name", "download"})
	promSessionLimiterRejected = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "webtor_http_proxy_session_limiter_rejected_total",
		Help: "HTTP Proxy requests the session limiter refused with 429, by the cap that refused them",
	}, []string{"reason"})
)

func init() {
	prometheus.MustRegister(promHTTPProxyRequestDuration)
	prometheus.MustRegister(promHTTPProxyRequestTTFB)
	prometheus.MustRegister(promHTTPProxyRequestSize)
	prometheus.MustRegister(promHTTPProxyRequestCurrent)
	prometheus.MustRegister(promHTTPProxyRequestTotal)
	prometheus.MustRegister(promHTTPProxyThrottleWait)
	prometheus.MustRegister(promHTTPProxyThrottledDuration)
	prometheus.MustRegister(promHTTPProxyThrottledDownstream)
	prometheus.MustRegister(promHTTPProxyThrottleRatio)
	prometheus.MustRegister(promSessionLimiterRejected)
}

func NewWeb(c *cli.Context, parser *URLParser, r *Resolver, pr *HTTPProxy, claims *Claims, bp *HybridBucketPool, ch *ClickHouse, ah *AccessHistory, sl *SessionLimiter, callers *InternalCallers, gate *PrivateGate) *Web {
	// Session stats share the limiter's Redis client, when there is one.
	var rc redis.UniversalClient
	if bp != nil {
		rc = bp.rc
	}
	return &Web{
		host:             c.String(webHostFlag),
		port:             c.Int(webPortFlag),
		baseURL:          fmt.Sprintf("http://%s:%d", c.String(torrentHTTPProxyHostFlag), c.Int(torrentHTTPProxyPortFlag)),
		parser:           parser,
		r:                r,
		pr:               pr,
		claims:           claims,
		bucket:           bp,
		clickHouse:       ch,
		ah:               ah,
		bandwidthLimit:   c.Bool(useBandwidthLimitFlag),
		sl:               sl,
		enforceSessionIP: c.Bool(enforceSessionIPFlag),
		stats:            NewSessionStats(rc),
		callers:          callers,
		gate:             gate,
		missing:          newMissingSources(missingSourceTTL),
		closing:          make(chan struct{}),
		gs:               cs.NewGracefulServer(cs.ShutdownTimeout(c)),
	}
}

// missingSourceTTL is how long a session's request to a service is answered
// 404 (or 424) after that service's own read of the source was. A file the
// torrent does not have stays missing; the TTL bounds the map, and a 404 that
// was passing: torrent-store's NotFound for a hash it missed 10 times in a
// minute, or a 404 from S3 behind the seeder's redirect. A link's 424 is
// passing by nature (its source did not answer, or answered busy). hls.js does
// not retry a 4xx as it does a 502, so such a refusal holds for the whole TTL;
// 15 s still cuts a downloader's loop (0.84 req/s on 2026-10-19) to one read
// per TTL.
const missingSourceTTL = 15 * time.Second

// keptRefusal is a source edge's 404 or 424 to a service's read, kept for
// the session (see missingKey) with the two headers link-seeder sends with
// it, "" when absent.
type keptRefusal struct {
	status     int
	linkError  string // X-Link-Error
	retryAfter string // Retry-After
}

// errNotKept: the kept refusal expired between Status and Get.
var errNotKept = errors.New("not kept")

// No Capacity: the TTL alone bounds the map.
func newMissingSources(ttl time.Duration) *lazymap.LazyMap[keptRefusal] {
	return lazymap.New[keptRefusal](&lazymap.Config{Expire: ttl})
}

// missingKey names the source src as the service svc read it for a session.
func missingKey(svc, sessionID string, src *Source) string {
	return svc + "|" + sessionID + "|" + src.InfoHash + "|" + src.Path
}

func RegisterWebFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.StringFlag{
			Name:   webHostFlag,
			Usage:  "listening host",
			Value:  "",
			EnvVar: "WEB_HOST",
		},
		cli.IntFlag{
			Name:   webPortFlag,
			Usage:  "http listening port",
			Value:  8080,
			EnvVar: "WEB_PORT",
		},
		cli.StringFlag{
			Name:   torrentHTTPProxyHostFlag,
			Usage:  "torrent http proxy host",
			EnvVar: "TORRENT_HTTP_PROXY_SERVICE_HOST",
		},
		cli.IntFlag{
			Name:   torrentHTTPProxyPortFlag,
			Usage:  "torrent http proxy port",
			Value:  8080,
			EnvVar: "TORRENT_HTTP_PROXY_SERVICE_PORT",
		},
		cli.BoolFlag{
			Name:   useBandwidthLimitFlag,
			Usage:  "use bandwidth limit",
			EnvVar: "USE_BANDWIDTH_LIMIT",
		},
		cli.BoolTFlag{
			Name:   enforceSessionIPFlag,
			Usage:  "reject requests whose client IP doesn't match the remoteAddress claim in the JWT (normalized to /24 for v4, /64 for v6). Disable to unblock mobile users if false positives appear.",
			EnvVar: "ENFORCE_SESSION_IP",
		},
	)
}

// sameSubnet reports whether two IP strings share the same subnet prefix
// (/24 for IPv4, /64 for IPv6). Returns true when either side is unparseable
// so we fail open rather than 429 a legitimate user on a malformed claim.
func sameSubnet(a, b string) bool {
	ipA := parseClientIP(a)
	ipB := parseClientIP(b)
	if ipA == nil || ipB == nil {
		return true
	}
	if v4a, v4b := ipA.To4(), ipB.To4(); v4a != nil && v4b != nil {
		return v4a.Mask(net.CIDRMask(24, 32)).Equal(v4b.Mask(net.CIDRMask(24, 32)))
	}
	if ipA.To4() != nil || ipB.To4() != nil {
		return false // one is v4, other is v6
	}
	return ipA.Mask(net.CIDRMask(64, 128)).Equal(ipB.Mask(net.CIDRMask(64, 128)))
}

func parseClientIP(s string) net.IP {
	s = strings.TrimSpace(s)
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	return net.ParseIP(s)
}

// escapePathSegments percent-encodes every segment of a decoded path so it
// can be glued into a URL. src.Path is url.URL.Path — already decoded — so a
// file name containing '#', '?' or '%' must be re-encoded before it is
// handed to services that parse X-Source-Url as a URL (content-prober's
// ffprobe, content-transcoder's ffmpeg, srt2vtt, video-info): an unescaped
// '#' cuts the path at the fragment and the seeder is asked for a file that
// does not exist. Slashes are kept, everything else follows url.PathEscape.
// Seen with "Celeb vagyok… - S02 - 2008#10#27 - ….mkv" (2026-09-18): 118
// "probing failed" over 51 torrents in a week were this.
func escapePathSegments(p string) string {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

// headerEscaper percent-encodes the bytes net/http sends no header with: the
// control ones but a tab. A torrent's file may have one in its name, and every
// request for it was a 502: an archive holding the file was cut there each time
// (2026-12-31, a DEL in five names, 1,700 requests in 7 hours). Only these
// bytes, not the "%" either, so every value sent before goes out unchanged. A
// service that looks the escaped path up finds no such file (vault-mod then
// redirects to the source), unless the torrent has one literally named so: the
// two then share a cache key too.
var headerEscaper = func() *strings.Replacer {
	var pairs []string
	for c := 0; c <= 0x7f; c++ {
		if (c < ' ' && c != '\t') || c == 0x7f {
			pairs = append(pairs, string(rune(c)), fmt.Sprintf("%%%02X", c))
		}
	}
	return strings.NewReplacer(pairs...)
}()

// throttleRatio is the share of total that was spent blocked in the limiter,
// clamped to [0, 1].
func throttleRatio(waited, total time.Duration) float64 {
	if total <= 0 {
		return 0
	}
	return math.Min(math.Max(waited.Seconds()/total.Seconds(), 0), 1)
}

// throttleRatioMinSize is the smallest response, in bytes, whose throttle
// ratio is observed under the token rate; an unparsable rate observes none.
func throttleRatioMinSize(rate string) int {
	bytesPerSec, err := rateBytesPerSec(rate)
	if err != nil {
		return math.MaxInt
	}
	return max(throttleRatioMinBytes, int(math.Ceil(throttleRatioMinRateSeconds*bytesPerSec)))
}

// isEventStream reports whether the response is Server-Sent Events, the way
// ReverseProxy recognises it for immediate flushing.
func isEventStream(h http.Header) bool {
	mt, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	return mt == "text/event-stream"
}

func (s *Web) getIP(r *http.Request) string {
	forwarded := r.Header.Get("X-FORWARDED-FOR")
	if forwarded != "" {
		return strings.Split(forwarded, ",")[0]
	}
	return r.RemoteAddr
}

// setModHeaders sets X-Mod-Type and X-Mod-Extra in headers unconditionally:
// to the mod's values when src.Mod != nil, and to the empty string
// otherwise. Called unconditionally (not just when a mod is present) so a
// client-supplied X-Mod-Extra never reaches a downstream service.
func setModHeaders(headers map[string]string, src *Source) {
	headers["X-Mod-Type"] = ""
	headers["X-Mod-Extra"] = ""
	if src.Mod != nil {
		headers["X-Mod-Type"] = src.Mod.Type
		headers["X-Mod-Extra"] = src.Mod.Extra
	}
}

func (s *Web) proxyHTTP(w http.ResponseWriter, r *http.Request, src *Source, logger *logrus.Entry) {
	wi := NewResponseWrtierInterceptor(w)
	w = wi
	// Taken here, before anything derives r's context: errorHandler tells a
	// client that left from thp's own cancellations by this one.
	outcome := &proxyOutcome{client: r.Context()}
	// Set when the request is answered from a kept 404 or 424 (see s.missing).
	missingSource := false
	apiKey := r.URL.Query().Get("api-key")
	claims, err := s.claims.Get(r.URL.Query().Get("token"), apiKey)
	if err != nil {
		// Demote the two known-noisy classes to Debug so dashboards aren't
		// dominated by stale-embed traffic (cosmic-crab.buzz and similar
		// hot-link sites with cached/truncated tokens). They generate ~5%
		// of all thp log lines and are not actionable from our side. The
		// 403 still goes back to the client; we just stop shouting about
		// it.
		errMsg := err.Error()
		if strings.Contains(errMsg, "Token is expired") ||
			strings.Contains(errMsg, "invalid number of segments") {
			logger.WithError(err).Debug("failed to get claims (expired/malformed)")
		} else {
			logger.WithError(err).Warn("failed to get claims")
		}
		writeRefusal(w, r, http.StatusForbidden, pageLinkInvalid)
		return
	}

	// If the token carries a `hash` claim, it's bound to that specific torrent
	// and any mismatch is treated as forgery (prevents replay across content).
	// A request that names no torrent (/ext/<url>) is outside the binding:
	// web-ui binds a free viewer's primary token whenever grace is on, and
	// the subtitles a viewer uploads come through /ext/ on it, so every one
	// a free viewer loaded was refused here. A grace token stays bound
	// there: web-ui never sends one to /ext/, and on it external-proxy would
	// relay any URL at the grace rate.
	if boundHash, _ := claims["hash"].(string); boundHash != "" && (src.addressesTorrent() || isGraceToken(claims)) && boundHash != src.InfoHash {
		logger.WithFields(logrus.Fields{
			"infohash":   src.InfoHash,
			"bound_hash": boundHash,
		}).Warn("token hash mismatch")
		writeRefusal(w, r, http.StatusForbidden, pageLinkInvalid)
		return
	}

	// The private torrent gate, before the limiter, the kept 404s and
	// routing, so on every edge; /ext/ names no torrent. A refusal is one
	// line without the token; allowed is named in the closing line.
	gateOutcome := ""
	if s.gate != nil && src.addressesTorrent() {
		v := s.gate.check(claims, src)
		gateOutcome = v.outcome
		if v.status != 0 {
			l := logger.WithFields(logrus.Fields{"infohash": src.InfoHash, "outcome": v.outcome})
			if v.cause != "" {
				l = l.WithField("cause", v.cause)
			}
			l.Warn("private gate refused")
			// A navigation gets a page; anything else the reason as text, or
			// a failed lookup's bare status.
			if v.outcome == gateLookupError || isNavigation(r) {
				writeRefusal(w, r, v.status, v.page())
			} else {
				http.Error(w, "private_torrent: "+v.outcome, v.status)
			}
			return
		}
	}

	// How to route: a request without X-Forwarded-For did not come through
	// the ingress, and its caller does not sit on the node rest-api sent the
	// viewer to (see preferLocal). Not who is calling: nginx-vod passes the
	// viewer's X-Forwarded-For on with its subrequests.
	src.Internal = r.Header.Get("X-FORWARDED-FOR") == ""

	// Who is calling, for limits and accounting: a pod of one of our services
	// fetching on the viewer's behalf (internal), or anyone else (external),
	// by the connection's peer and nothing the client can write. Only an
	// external request takes a session limiter slot, draws on the session's
	// bandwidth bucket and counts in its session stats: the viewer's own
	// request to that service already has. Until 2026-09-27 this was the
	// X-Forwarded-For above, so nginx-vod's mp4 reads were the viewer's
	// second request: they took slots of the session's caps (429 mid-segment,
	// the client got 502) and paid the tier's rate a second time (441 such
	// reads in 5 minutes spent 58% of their time in the limiter).
	source := External
	caller, internal := s.callers.Caller(r.RemoteAddr)
	if internal {
		source = Internal
	}

	ads := false

	role := "nobody"
	if r, ok := claims["role"].(string); ok {
		role = r
	}
	if r, ok := claims["ads"].(bool); ok {
		ads = r
	}
	domain := tokenDomain(claims)

	sessionID := ""
	if sid, ok := claims["sessionID"].(string); ok {
		sessionID = sid
	}

	// Set by ingress-nginx and logged there as $req_id: joins this request
	// to what the client actually received behind the ingress buffer.
	reqID := r.Header.Get("X-Request-ID")

	if s.enforceSessionIP && source == External && sessionID != "" {
		if bound, ok := claims["remoteAddress"].(string); ok && bound != "" {
			reqIP := s.getIP(r)
			if !sameSubnet(bound, reqIP) {
				logger.WithFields(logrus.Fields{
					"session_id": sessionID,
					"session_ip": bound,
					"request_ip": reqIP,
					"infohash":   src.InfoHash,
					"path":       redactURL(src.Path),
				}).Warn("session IP mismatch")
				writeRefusal(w, r, http.StatusTooManyRequests, pageOtherNetwork)
				return
			}
		}
	}

	if s.sl != nil && s.sl.Enabled() && source == External {
		release, reason := s.sl.Acquire(sessionID, src.InfoHash, s.sl.limiterPath(src), s.getIP(r))
		if release == nil {
			logger.WithFields(logrus.Fields{
				"session_id": sessionID,
				"infohash":   src.InfoHash,
				"path":       redactURL(src.Path),
				"request_ip": s.getIP(r),
				"reason":     reason,
			}).Warn("session limiter rejected")
			s.refuseLimited(w, r, reason)
			return
		}
		defer release()
	}

	wi.resolveSize = func(statusCode int) prometheus.Counter {
		return promHTTPProxyRequestSize.WithLabelValues(
			domain,
			role,
			string(source),
			src.GetEdgeName(),
			strconv.Itoa(statusCode/100*100),
		)
	}

	// Set once the bandwidth limiter wraps the writer below; nil means the
	// response was not throttled at all (internal caller, no rate in the
	// token, limiting off), which is not the same as throttled for 0 s.
	var tw *ThrottledResponseWriter

	promHTTPProxyRequestCurrent.WithLabelValues(string(source), role, src.GetEdgeName()).Inc()
	defer func() {
		if outcome.clientGone {
			// errorHandler wrote the 502 it always did (a half-closed
			// client still reads it); from here on, what thp records.
			wi.statusCode = StatusClientClosedRequest
		}
		if internal && src.Mod == nil && s.parser.configs.IsSource(src.Type) && sessionID != "" && (wi.statusCode == http.StatusNotFound || wi.statusCode == http.StatusFailedDependency) {
			// The source edge has no such file for caller's read, or cannot
			// read it now: see the check after this defer.
			kr := keptRefusal{wi.statusCode, wi.Header().Get("X-Link-Error"), wi.Header().Get("Retry-After")}
			_, _ = s.missing.Get(missingKey(caller, sessionID, src), func() (keptRefusal, error) { return kr, nil })
		}
		duration := time.Since(wi.start)
		blocked := wi.Blocked()
		if s.clickHouse != nil && wi.bytesWritten > 0 && wi.GroupedStatusCode() == 200 {
			err := s.clickHouse.Add(&StatRecord{
				ApiKey:        apiKey,
				BytesWritten:  uint64(wi.bytesWritten),
				Domain:        domain,
				Duration:      uint64(duration.Milliseconds()),
				Edge:          src.GetEdgeName(),
				GroupedStatus: uint64(wi.GroupedStatusCode()),
				InfoHash:      src.InfoHash,
				OriginalPath:  src.OriginPath,
				Path:          src.Path,
				Role:          role,
				SessionID:     sessionID,
				Source:        string(source),
				Status:        uint64(wi.statusCode),
				TTFB:          uint64(wi.ttfb.Milliseconds()),
				Timestamp:     time.Now(),
				Ads:           ads,
			})
			if err != nil {
				logger.WithError(err).Warn("failed to store data to ClickHouse")
			}
		}
		promHTTPProxyRequestDuration.WithLabelValues(string(source), role, src.GetEdgeName(), strconv.Itoa(wi.GroupedStatusCode())).Observe(duration.Seconds())
		if wi.bytesWritten > 0 {
			promHTTPProxyRequestTTFB.WithLabelValues(string(source), role, src.GetEdgeName(), strconv.Itoa(wi.GroupedStatusCode())).Observe(wi.ttfb.Seconds())
		}
		promHTTPProxyRequestCurrent.WithLabelValues(string(source), role, src.GetEdgeName()).Dec()
		promHTTPProxyRequestTotal.WithLabelValues(string(source), role, src.GetEdgeName(), strconv.Itoa(wi.GroupedStatusCode())).Inc()
		rate, _ := claims["rate"].(string)
		fields := logrus.Fields{
			"domain":     domain,
			"role":       role,
			"source":     string(source),
			"edge":       src.GetEdgeName(),
			"infohash":   src.InfoHash,
			"path":       redactURL(src.Path),
			"ttfb":       wi.ttfb.Seconds(),
			"duration":   duration.Seconds(),
			"status":     strconv.Itoa(wi.statusCode),
			"rate":       rate,
			"session_id": sessionID,
			"referer":    redactURL(r.Referer()),
			"bytes":      wi.bytesWritten,
			// Time blocked handing bytes downstream; what is left of
			// duration after it and throttled is upstream and TTFB.
			"downstream_blocked": blocked.Seconds(),
		}
		if reqID != "" {
			fields["req_id"] = reqID
		}
		if internal {
			// The service whose pod made the request.
			fields["caller"] = caller
		}
		if missingSource {
			// thp answered from a kept 404 or 424; the edge never saw the
			// request.
			fields["missing_source"] = true
		}
		if gateOutcome == gateAllowed {
			fields["private_gate"] = gateOutcome
		}
		if tw != nil {
			waited := tw.Waited()
			fields["throttled"] = waited.Seconds()
			// Status streams (the seeder's ?stats=true, warmup) hold a
			// limited connection for minutes and barely write: not content
			// throughput, so they are logged but kept out of every metric.
			if !isEventStream(wi.Header()) {
				edge := src.GetEdgeName()
				promHTTPProxyThrottleWait.WithLabelValues(string(source), role, edge).Add(waited.Seconds())
				promHTTPProxyThrottledDuration.WithLabelValues(string(source), role, edge).Add(duration.Seconds())
				promHTTPProxyThrottledDownstream.WithLabelValues(string(source), role, edge).Add(blocked.Seconds())
				if wi.GroupedStatusCode() == 200 && wi.bytesWritten >= throttleRatioMinSize(rate) {
					// The seeder serves an attachment whenever the key is
					// present; rest-api spells it download=true.
					_, download := r.URL.Query()["download"]
					promHTTPProxyThrottleRatio.WithLabelValues(role, edge, strconv.FormatBool(download)).Observe(throttleRatio(waited, duration))
				}
			}
		}
		l := logger.WithFields(fields)
		if outcome.err != nil {
			l = l.WithError(outcome.err)
		}
		switch {
		case wi.statusCode == StatusClientClosedRequest:
			// The client left before the upstream answered: not a failure
			// to serve, so not Warn. A long duration is a client that gave
			// up waiting for headers: 2,036 of the seeder's 4,131 external
			// ones on 2026-09-25 ended at 30 s or 60 s, client timeouts on
			// a seeder that had not answered yet.
			l.Info("client closed request")
		case wi.GroupedStatusCode() == 500:
			l.Error("failed to serve request")
		case wi.GroupedStatusCode() == 200:
			l.Info("request served successfully")
		default:
			l.Warn("bad request")
		}
	}()

	// Kept for missingSourceTTL, under (caller, session, infohash, path): the
	// source edge's 404 (the seeder's, or an idPrefix edge's) to an internal
	// caller's mod-less read of a torrent's file, for a token with a session
	// (a 404 from where the seeder redirected the read, S3, counts too).
	// Nothing else: not an external 404 (rest-api's
	// ?done probe: "not cached"), not an /ext/<url> source's (external-proxy's
	// 404 can be the remote's passing state). A request of that session to the
	// service of that name for that file is answered 404 without asking it: it
	// would not find the file now either. nginx-vod in remote
	// mode answers a source's 404 with 502, or, once its metadata cache let
	// it send a segment's headers, by closing the connection: EOF here, 502
	// on the wire. Downloaders that encode a playlist's URL twice (a literal
	// %20 the seeder rightly does not find) retry such a 502 without end:
	// 1,505 times in 30 minutes from one session on 2026-10-19. Per session,
	// so one viewer's mangled URL never answers another's request. Per pod:
	// the viewer's request goes to the node's own nginx-vod (preferLocalNode)
	// and its reads come back to the node's thp (the Service's
	// internalTrafficPolicy Local). Where they do not, nothing is found here
	// and the request goes on as it did. A source edge's 424 (link-seeder: the
	// source did not answer, or answered busy) is kept the same way, and so is
	// what link-seeder sends with a refusal, X-Link-Error and Retry-After:
	// the viewer's player reads them (exposeLinkHeaders) and shows the link's
	// card instead of retrying nginx-vod's 502 for ~19 min (url-import facts
	// 80, variant B). The seeder sends neither: its 404 is answered as before.
	key := missingKey(src.GetEdgeName(), sessionID, src)
	if st, _ := s.missing.Status(key); st == lazymap.Done {
		// Expired since Status: errNotKept, and the request goes on.
		if kr, err := s.missing.Get(key, func() (keptRefusal, error) { return keptRefusal{}, errNotKept }); err == nil {
			missingSource = true
			if kr.linkError != "" {
				w.Header().Set("X-Link-Error", kr.linkError)
			}
			if kr.retryAfter != "" {
				w.Header().Set("Retry-After", kr.retryAfter)
			}
			page := pageNotFound
			if kr.status == http.StatusFailedDependency {
				page = pageTemporary
			}
			writeRefusal(w, r, kr.status, page)
			return
		}
	}

	// The verified token's role, "" when it has none ("nobody" above is a
	// metric label, not the token's). Set like every header here, so a
	// client's own X-Role never reaches a service: the seeder takes role
	// vault as Vault checking its copy and reads the torrent, not that copy.
	tokenRole, _ := claims["role"].(string)
	// The same for the verified token's uid, on every edge: the seeder picks
	// the account a private torrent downloads under by it. Named apart from
	// the unsigned X-User-Id that rest-api copies from its callers.
	uid, _ := claims["uid"].(string)
	// What a write token allows, for the seeder's uploads, which do not read
	// the token: set like X-Uid, empty unless granted. Only from a token
	// verified under the API secret (without one Get takes any token, and an
	// empty key is one anyone signs with) that carries exp: golang-jwt checks
	// exp only when it is there, and a write token must not live for good.
	uploadUp, uploadLim, internalCall := "", "", ""
	if s.claims.apiSecret != "" && claims.VerifyExpiresAt(time.Now().Unix(), true) {
		uploadUp, _ = claims["up"].(string)
		// A JSON number is a float64 here, exact up to 2^53; only a whole
		// one is the decimal integer the header carries.
		if lim, ok := claims["lim"].(float64); ok && lim == math.Trunc(lim) {
			uploadLim = strconv.FormatFloat(lim, 'f', -1, 64)
		}
		if claims["internal"] == true {
			internalCall = "true"
		}
	}

	headers := map[string]string{
		"X-Source-Url":  s.baseURL + "/" + src.InfoHash + escapePathSegments(src.Path) + "?" + src.Query,
		"X-Proxy-Url":   s.baseURL,
		"X-Info-Hash":   src.InfoHash,
		"X-Path":        src.Path,
		"X-Origin-Path": src.OriginPath,
		"X-Full-Path":   "/" + src.InfoHash + "/" + url.PathEscape(strings.TrimPrefix(src.Path, "/")),
		"X-Token":       src.Token,
		"X-Api-Key":     apiKey,
		"X-Session-ID":  sessionID,
		"X-Role":        tokenRole,
		"X-Uid":         uid,
		"X-Upload-Up":   uploadUp,
		"X-Upload-Lim":  uploadLim,
		"X-Internal":    internalCall,
	}

	// Set unconditionally, like every other X-* header above: the mod
	// segment is stripped from the path the service sees, so its type and
	// argument travel as headers (e.g. ~tr:pt → "tr", "pt"). A source can be
	// mod-less even when its first path segment happens to equal a mod name
	// (GET /tr/<hash>/... is a valid mod-less source), so a client-supplied
	// X-Mod-Type/X-Mod-Extra must never survive unmodified: Set with an
	// empty string overwrites whatever the client sent.
	setModHeaders(headers, src)

	rate, ok := claims["rate"].(string)
	if ok {
		headers["X-Download-Rate"] = rate
	}

	if s.bandwidthLimit && source == External {
		b, err := s.bucket.Get(claims)
		if err != nil {
			logger.WithError(err).Errorf("failed to get bucket")
			writeRefusal(w, r, http.StatusInternalServerError, pageServerError)
			return
		}
		if b != nil {
			tw = NewThrottledRequestWrtier(w, b)
			w = tw
		}
	}

	for k, v := range headers {
		// torrent-archiver packs the directory X-Origin-Path names: an escaped
		// one names none, and the archive would come out empty with a 200.
		// Sent as it is, the request fails.
		if src.GetEdgeType() != "arch" {
			v = headerEscaper.Replace(v)
		}
		r.Header.Set(k, v)
	}

	pr, err := s.pr.Get(src, claims, logger)

	if err != nil {
		// A panic in a lookup's loader is this error, one line without its
		// site: lazymap keeps the stack aside, and net/http no longer sees it.
		l := logger
		var pe *lazymap.PanicError
		if errors.As(err, &pe) {
			l = l.WithField("stack", string(pe.Stack))
		}
		l.WithError(err).Errorf("failed to get proxy")
		writeRefusal(w, r, http.StatusInternalServerError, pageServerError)
		return
	}
	if pr == nil {
		writeRefusal(w, r, http.StatusNotImplemented, pageLinkBroken)
		return
	}
	if s.pr.maxRetries > 0 {
		r = WithRetryContext(r, &RetryContext{
			Src:               src,
			Claims:            claims,
			Logger:            logger,
			SvcLoc:            s.pr.r.svcLoc,
			Cfg:               s.pr.r.cfg,
			Transport:         s.pr.transport,
			ExternalTransport: s.pr.externalTransport,
			MaxRetries:        s.pr.maxRetries,
			RetryDelay:        s.pr.retryDelay,
		})
	}
	// Rules are a torrent's: grace rewrites its playlists. An /ext/ source
	// passes the hash binding on a free viewer's primary, which carries the
	// grace rule, and is a body of any URL's choosing: the rewrite must not
	// read it.
	if src.addressesTorrent() {
		r = WithRulesContext(r, &RulesContext{
			Claims:       claims,
			PrimaryToken: r.URL.Query().Get("token"),
			InfoHash:     src.InfoHash,
		})
	}
	r = WithFileKey(r, src.InfoHash, src.Path)
	// The file the client sees is the mod's output, when there is a mod.
	filePath := src.Path
	if src.Mod != nil {
		filePath = src.Mod.Path
	}
	_, download := r.URL.Query()["download"]
	r = withAttachmentRequest(r, filePath, download, src.GetEdgeType() == "ext")
	r = withProxyOutcome(r, outcome)
	// A session's own content feeds GET /session-stats. Internal requests
	// are our services fetching on a viewer's behalf (web-ui's own fetches
	// come through the public ingress in prod: external, and they count);
	// grace segment tokens carry no session yet. The stream answers for 40-hex
	// infohashes, and checkHash lets any first segment with 5 hex digits in
	// it through: a key under anything else would be kept and never read. A
	// `done` key is rest-api's cache probe on the viewer's token, answered
	// with a status and no content (the seeder dispatches on the key, as on
	// `stats` below): not the viewer's transfer.
	_, cacheProbe := r.URL.Query()["done"]
	if source == External && sessionID != "" && isInfoHash(src.InfoHash) && !cacheProbe {
		sw := &sessionStatsWriter{
			ResponseWriter: w,
			stats:          s.stats,
			key:            sessionStatsKey{sessionID: sessionID, domain: domain, infoHash: strings.ToLower(src.InfoHash)},
		}
		if isGraceToken(claims) {
			// Its bytes and its time open are the viewer's; its rate and its
			// limiter's wait are the grace window's, not the tier's.
			sw.grace = true
		} else {
			sw.rate, sw.tw = rate, tw
		}
		defer sw.done()
		w = sw
	}
	// The seeder's ?stats event stream (web-ui's status page) never ends on
	// its own: left to the drain, one open status page holds every rollout
	// for the whole shutdown timeout and is cut at its end all the same. It
	// ends as Close begins, with the session-stats streams, and web-ui
	// reopens it on the new pod. The key, not the Content-Type: ?warmup is an
	// event stream too, and its end reads as "warmup complete".
	if _, ok := r.URL.Query()["stats"]; ok {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			select {
			case <-s.closing:
				cancel()
			case <-ctx.Done():
			}
		}()
		r = r.WithContext(ctx)
	}
	pr.ServeHTTP(w, r)
}

// Listen binds the web port. run() calls it before any servable starts: the
// probe answers Ready as soon as it listens, and the DaemonSet's maxSurge 1
// retires the old pod on that, so the port must be bound first. Connections
// made before Serve wait in the backlog.
func (s *Web) Listen() error {
	addr := fmt.Sprintf("%s:%d", s.host, s.port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return errors.Wrap(err, "failed to web listen to tcp connection")
	}
	s.ln = lowatListener{ln}
	return nil
}

// notsentLowat caps what a connection may hold queued but not yet sent. A
// reader that stops (a paused or slow client, or torrent-archiver stalled
// behind one) otherwise leaves its send queue to grow to the node's
// tcp_wmem max, 16 MiB, kept that high for clients far away. 2026-10-03 on
// worker62 such queues held 902 MiB toward torrent-archiver alone, a quarter
// of the node's TCP memory, which sat at 95% of the pressure threshold.
// Bytes in flight are not capped, so a fast client keeps its speed.
const notsentLowat = 1 << 20

// lowatListener sets notsentLowat on every connection it accepts.
type lowatListener struct{ net.Listener }

func (l lowatListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if tc, ok := c.(*net.TCPConn); ok {
		if rc, err := tc.SyscallConn(); err == nil {
			_ = rc.Control(func(fd uintptr) {
				_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, notsentLowat)
			})
		}
	}
	return c, nil
}

// Serve serves on the port Listen bound, binding it first if Listen was not
// called. After Close, or once Close has drained it, it returns nil.
func (s *Web) Serve() error {
	if s.ln == nil {
		if err := s.Listen(); err != nil {
			return err
		}
	}
	logrus.Infof("serving Web at %v", s.ln.Addr())
	return s.gs.Serve(&http.Server{
		Handler:        s.newMux(),
		MaxHeaderBytes: 50 << 20,
	}, s.ln)
}

func (s *Web) newMux() *http.ServeMux {
	mux := http.NewServeMux()

	var ip net.IP
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		addrs, _ := i.Addrs()
		for _, addr := range addrs {
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
		}
	}

	mux.HandleFunc("/debug", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "Current ip:\t%v\n", ip.String())
		_, _ = fmt.Fprintf(w, "Remote addr:\t%v\n", r.RemoteAddr)
	})

	mux.HandleFunc("/speedtest", s.handleSpeedtest)

	mux.HandleFunc(sessionStatsPath, s.handleSessionStats)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" ||
			strings.HasPrefix(r.URL.Path, "/favicon") ||
			strings.HasPrefix(r.URL.Path, "/ads.txt") ||
			strings.HasPrefix(r.URL.Path, "/robots.txt") {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.WriteHeader(200)
			return
		}
		logger := logrus.WithFields(logrus.Fields{
			"URL":  redactURL(r.URL.String()),
			"Host": r.Host,
		})

		src, err := s.parser.Parse(r.URL)

		if err != nil {
			// The URL is the client's input: a bad hash, an empty path or an
			// invalid mod argument is their error, not ours.
			logger.WithError(err).Warn("failed to parse url")
			writeRefusal(w, r, http.StatusBadRequest, pageLinkBroken)
			return
		}

		logger = logger.WithFields(logrus.Fields{
			"InfoHash": src.InfoHash,
			"Path":     redactURL(src.Path),
		})

		w.Header().Set("Access-Control-Allow-Origin", "*")

		newPath := ""

		if src.Mod != nil {
			newPath = src.Mod.Path
		} else {
			newPath = src.Path
		}
		r.URL.Path = newPath

		s.proxyHTTP(w, r, src, logger)

	})
	return mux
}

// Close shuts the web server down and returns once in-flight requests are
// done, so run() calls it before closing what their deferred work uses
// (ClickHouse). Streams that never end on their own end first (session-stats
// and the seeder's ?stats, see proxyHTTP): each would hold the drain for the
// whole timeout. Then the listener closes and in-flight requests (downloads)
// get up to the shutdown timeout, after which what is left is cut. The stats
// janitor stops last. Safe to call more than once, concurrently, and before
// Serve; every call waits for the drain.
// limiterRetryAfter is the Retry-After, in seconds, of a session limiter
// refusal: a client that honours it waits this long on top of the hold.
const limiterRetryAfter = "5"

// refuseLimited answers a request the session limiter refused: 429 with
// Retry-After (and, to a navigation, a page naming the cap), held for the
// limiter's rejectDelay first. Download managers that open more connections
// to one file than the per-path cap admits retry the surplus ones at once
// and without end: on 2026-09-27 one session made 24 requests a second, half
// of all refusals, and a handful of such sessions made the rest. Whether they
// honour Retry-After is not known. A client does wait for the answer before
// it retries on that connection, so the hold caps such a loop at one try per
// delay per connection whatever the client makes of the header. A held
// refusal costs a goroutine and a socket, never a slot; it ends early when
// the client leaves or thp shuts down.
func (s *Web) refuseLimited(w http.ResponseWriter, r *http.Request, reason string) {
	promSessionLimiterRejected.WithLabelValues(reason).Inc()
	if d := s.sl.rejectDelay; d > 0 {
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-r.Context().Done():
		case <-s.closing:
		}
		t.Stop()
	}
	w.Header().Set("Retry-After", limiterRetryAfter)
	writeRefusal(w, r, http.StatusTooManyRequests, s.sl.refusalPage(reason))
}

func (s *Web) Close() {
	s.closeOnce.Do(func() { close(s.closing) })
	s.gs.Close()
	s.stats.Close()
}

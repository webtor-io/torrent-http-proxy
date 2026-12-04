package services

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"context"

	"github.com/golang-jwt/jwt/v4"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
)

var (
	promRetryAttempts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "webtor_http_proxy_retry_attempts_total",
		Help: "Total number of upstream retry attempts; same_pod: the attempt went back to the pod that cut the stream (empty for exhausted, which is no attempt)",
	}, []string{"outcome", "same_pod"})
	promRetryUnanswered = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "webtor_http_proxy_retry_unanswered_total",
		Help: "GET/HEAD requests the upstream did not answer at all, by what their one retry met: success (a response, any status), failure (no response either), no_pod (no pod to retry on), client_gone (the client left first); slow: not retried, an attempt on a source edge failed after over 60 s",
	}, []string{"outcome"})
)

func init() {
	prometheus.MustRegister(promRetryAttempts, promRetryUnanswered)
}

// retryUnansweredWithin: an unanswered attempt that took longer is not
// retried (see retryUnanswered). A var for tests.
var retryUnansweredWithin = 60 * time.Second

type retryContextKey struct{}

// RetryContext carries per-request data needed to reconnect to an alternative pod.
type RetryContext struct {
	Src               *Source
	Claims            jwt.MapClaims
	Logger            *logrus.Entry
	SvcLoc            *ServiceLocation
	Cfg               *ServicesConfig
	Transport         *http.Transport
	ExternalTransport *http.Transport
	MaxRetries        int
	RetryDelay        time.Duration
}

// WithRetryContext injects RetryContext into the request context.
func WithRetryContext(r *http.Request, rc *RetryContext) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), retryContextKey{}, rc))
}

// retryTransport wraps a RoundTripper. On successful 200/206 responses it replaces
// resp.Body with a retryingReadCloser that transparently reconnects if the
// upstream connection breaks mid-transfer: first to the same pod, then to
// another pod on the same node. A seeder's 503 busy goes once to another pod
// (retryBusy), and so does a GET or HEAD that got no answer at all
// (retryUnanswered).
type retryTransport struct {
	http.RoundTripper
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rc, _ := req.Context().Value(retryContextKey{}).(*RetryContext)
	// A GET or HEAD without a body asks the same of any pod, any number of
	// times.
	replayable := rc != nil && (req.Method == http.MethodGet || req.Method == http.MethodHead) &&
		(req.Body == nil || req.Body == http.NoBody)
	start := time.Now()
	resp, answered, err := t.try(req, rc)
	// Pods this request already failed on, for retryBusy to leave out: one
	// that reset the connection is not on the ignore list (only a refusal is).
	var failed []string
	if err != nil && replayable && !answered && (isRetryableError(err) || errors.Is(err, io.EOF)) {
		failed = []string{hostIP(req.URL.Host)}
		req, resp, err = t.retryUnanswered(req, rc, err, time.Since(start))
	}
	if err != nil {
		return nil, err
	}

	if rc == nil || resp.Body == nil || rc.MaxRetries <= 0 {
		return resp, nil
	}
	if resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("X-Seeder-Reason") == "busy" {
		if r, re := t.retryBusy(req, rc, failed); re != nil {
			_ = resp.Body.Close()
			req, resp = r, re
		}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return resp, nil
	}

	// Resume offset must reflect what the upstream actually served, not what
	// the request asked for: a 200 means Range was ignored (or absent) and
	// the stream starts at byte 0; a 206's true start lives in Content-Range
	// (the server may clamp). Suffix ranges ("bytes=-N") have no absolute
	// start without knowing the object size — if the 206 carries no
	// Content-Range to anchor on, retrying could only splice wrong bytes, so
	// leave the response unwrapped and let the client re-request.
	origStart := int64(0)
	if resp.StatusCode == http.StatusPartialContent {
		if s, ok := parseContentRangeStart(resp.Header.Get("Content-Range")); ok {
			origStart = s
		} else if start, _, _, ok := parseRange(req.Header.Get("Range")); ok {
			origStart = start
		} else {
			return resp, nil
		}
	}

	// The host of the attempt that failed last.
	failedHost := req.URL.Host
	// A pod that answered 200/206 is alive: the stream mostly ends because
	// the seeder cut it (its stall guard, its write deadline; 81% unexpected
	// EOF, 18% connection reset on 2026-10-06), and another pod would load
	// the whole torrent a second time on the node. So the first retry goes
	// back to the same pod while it is still a ready endpoint; after that,
	// and when it is gone, to another pod. A pod given up on is left out of
	// this request's later attempts only (tried). The shared ignore list,
	// which turns a pod off for every torrent for 30 s, is for a pod that
	// could not be reached: a dial error.
	samePodTried := false
	var tried []string

	reconnectFn := func(offset int64) (io.ReadCloser, bool, error) {
		newStart := origStart + offset
		failedIP := hostIP(failedHost)
		cfg, err := rc.serviceConfig()
		if err != nil {
			return nil, false, err
		}

		samePod := !samePodTried && rc.SvcLoc.Serves(cfg, failedIP)
		targetHost := failedHost
		if samePod {
			samePodTried = true
		} else {
			tried = append(tried, failedIP)
			// Resolve fallback target (same-node pod for K8s, same host for env).
			loc, err := rc.SvcLoc.GetFallback(cfg, rc.Src, tried, rc.Claims)
			if err != nil {
				return nil, false, errors.Wrap(err, "failed to resolve fallback")
			}
			targetHost = fmt.Sprintf("%s:%d", loc.IP, loc.Ports.HTTP)
		}
		failedHost = targetHost

		// Build a new request to the target: the first attempt's URL, its
		// host swapped, used as is, so the request-target goes out as it did
		// then (the transport writes RequestURI: EscapedPath, RawQuery
		// verbatim). Glued from the decoded Path, a name was cut at '#' or
		// '?' (the seeder answered 404) and did not parse or named another
		// file at '%'; printed and parsed again, a raw '#' in the query
		// would start a fragment.
		u := *req.URL
		u.Host = targetHost
		newReq := (&http.Request{Method: req.Method, URL: &u, Host: targetHost, Header: http.Header{}}).WithContext(req.Context())
		// Copy relevant headers from original request.
		for _, h := range []string{"X-Source-Url", "X-Proxy-Url", "X-Info-Hash", "X-Path", "X-Origin-Path", "X-Full-Path", "X-Token", "X-Api-Key", "X-Session-ID", "X-Download-Rate", "X-Mod-Type", "X-Mod-Extra", "X-Role", "X-Uid"} {
			if v := req.Header.Get(h); v != "" {
				newReq.Header.Set(h, v)
			}
		}
		newReq.Header.Set("Range", fmt.Sprintf("bytes=%d-", newStart))

		// The same chain as the first request, the pod's hop apart from its
		// redirects: a target the pod redirects to (vault's presigned URL,
		// s3-cache) that cannot be dialed says nothing about the pod.
		inner := &redirectFollowingTransport{rc.Transport, rc.ExternalTransport}
		newResp, err := inner.RoundTripper.RoundTrip(newReq)
		if err != nil {
			if isDialError(err) {
				ip, _, _ := net.SplitHostPort(targetHost)
				rc.SvcLoc.Ignore(ip)
			}
			return nil, samePod, errors.Wrap(err, "retry request failed")
		}
		if newResp, err = inner.follow(newReq, newResp); err != nil {
			return nil, samePod, errors.Wrap(err, "retry redirect failed")
		}
		if newResp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			// A 416 whose Content-Range total equals our resume offset means
			// the previous connection had already delivered the whole object
			// and just closed dirtily — that's a clean EOF, not a failure.
			totalStr := strings.TrimPrefix(newResp.Header.Get("Content-Range"), "bytes */")
			_ = newResp.Body.Close()
			if total, perr := strconv.ParseInt(totalStr, 10, 64); perr == nil && total == newStart {
				return nil, samePod, errUpstreamEOF
			}
			return nil, samePod, errors.Errorf("expected 206 on retry, got 416 (Content-Range %q, resume offset %d)", newResp.Header.Get("Content-Range"), newStart)
		}
		if newResp.StatusCode != http.StatusPartialContent {
			_ = newResp.Body.Close()
			return nil, samePod, errors.Errorf("expected 206 on retry, got %d", newResp.StatusCode)
		}

		return newResp.Body, samePod, nil
	}

	resp.Body = &retryingReadCloser{
		body:        resp.Body,
		reconnectFn: reconnectFn,
		expected:    resp.ContentLength,
		lastRead:    time.Now(),
		maxRetries:  rc.MaxRetries,
		retryDelay:  rc.RetryDelay,
		logger: logrus.WithFields(logrus.Fields{
			"component": "retry",
			"infohash":  rc.Src.InfoHash,
			"path":      redactURL(rc.Src.Path),
		}),
	}
	return resp, nil
}

// try sends r through t. answered: a byte of a response came back from r's
// own hop, a 1xx included, which ReverseProxy relays to the client as it
// arrives. A pod r's hop could not dial goes on the shared ignore list, as
// in reconnectFn, so that no request, this one's later attempts included,
// is sent to it for 30 s; an error after the pod answered (a redirect
// target that refuses) says nothing about the pod.
func (t *retryTransport) try(r *http.Request, rc *RetryContext) (*http.Response, bool, error) {
	var answered atomic.Bool
	r = r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
		GotFirstResponseByte: func() { answered.Store(true) },
	}))
	resp, err := t.RoundTripper.RoundTrip(r)
	if err != nil && rc != nil && !answered.Load() && isDialError(err) {
		rc.SvcLoc.Ignore(hostIP(r.URL.Host))
	}
	return resp, answered.Load(), err
}

// retryUnanswered sends req once more when the upstream sent nothing back:
// refused, or reset or closed before the first byte of a response. A seeder
// pod being replaced closes, at the end of its drain, the connections still
// waiting for headers, and refuses those that come after; on 2026-11-14 that
// reached clients as 152 502s in three rollout windows, 1.8-3.8% of the
// seeder's answers in each. The attempt goes to the pod the edge resolves to
// now, the failed one left out: the replacement or the torrent's runner-up,
// at once, a pause not making it a better pick. With no other pod (none
// left, or an Environment location: the same host), it waits RetryDelay,
// the pause body retries take (1 s by default), and picks again: the
// replacement may have become ready, the host may be back. One attempt: an
// upstream that is down for good costs the client one dial more, and at
// most one pause, not a series. On a source edge ("default" or one with
// idPrefix), only for an attempt that failed within retryUnansweredWithin
// (60 s) of being sent: a pod being replaced leaves the endpoints, sleeps
// 10 s in preStop, drains 20 s after SIGTERM and then resets, so a request
// sent to it up to the removal fails within ~32 s, and later than that
// only if it had already waited ~28 s for headers. The seeder's stall
// guard closes a request the same way after 10 min without data; a retry
// then has the other pod load the torrent and wait up to 10 min more. An
// idPrefix edge is held to the same rule as a requirement: its pods must
// be gone within 60 s of leaving the endpoints (the links plan sets
// preStop 10 s, grace 45 s). In the first 23 h 50 of 702 retries got an
// answer, and the 7 failed ones checked against the seeder's log were all
// its stall guard. Other edges have no such guard and may drain longer
// (nginx-vod: preStop 15 s, then 60 s), so there a late reset is still a
// pod being replaced. It returns the attempt's request and response; err
// when no attempt was made, the attempt's error when it failed too.
func (t *retryTransport) retryUnanswered(req *http.Request, rc *RetryContext, err error, waited time.Duration) (*http.Request, *http.Response, error) {
	logger := logrus.WithFields(logrus.Fields{
		"component": "retry",
		"infohash":  rc.Src.InfoHash,
		"path":      redactURL(rc.Src.Path),
		"req_id":    req.Header.Get("X-Request-ID"),
		"waited":    waited.Round(100 * time.Millisecond).Seconds(),
	}).WithError(err)
	if rc.Cfg.IsSource(rc.Src.GetEdgeType()) && waited > retryUnansweredWithin {
		logger.Info("upstream did not answer, too slow to retry")
		promRetryUnanswered.WithLabelValues("slow").Inc()
		return nil, nil, err
	}
	failed := hostIP(req.URL.Host)
	pick := func() (*Location, error) {
		cfg, err := rc.serviceConfig()
		if err != nil {
			return nil, err
		}
		return rc.SvcLoc.GetFallback(cfg, rc.Src, []string{failed}, rc.Claims)
	}
	loc, lerr := pick()
	if lerr != nil || loc.IP.String() == failed {
		select {
		case <-time.After(rc.RetryDelay):
		case <-req.Context().Done():
			promRetryUnanswered.WithLabelValues("client_gone").Inc()
			return nil, nil, req.Context().Err()
		}
		loc, lerr = pick()
	}
	if lerr != nil {
		logger.WithField("fallback_error", lerr.Error()).Warn("upstream did not answer, no pod to retry on")
		promRetryUnanswered.WithLabelValues("no_pod").Inc()
		return nil, nil, err
	}
	r := req.Clone(req.Context())
	r.URL.Host = fmt.Sprintf("%s:%d", loc.IP, loc.Ports.HTTP)
	resp, _, rerr := t.try(r, rc)
	if rerr != nil {
		outcome := "failure"
		if errors.Is(rerr, context.Canceled) {
			outcome = "client_gone"
		}
		logger.WithField("retry_error", rerr.Error()).Warn("upstream did not answer, retry failed")
		promRetryUnanswered.WithLabelValues(outcome).Inc()
		return nil, nil, rerr
	}
	logger.WithField("status", resp.StatusCode).Info("upstream did not answer, retried")
	promRetryUnanswered.WithLabelValues("success").Inc()
	return r, resp, nil
}

// retryBusy sends req once to another pod of its edge. A seeder pod at its
// cap of account clients answers a new uid 503 with X-Seeder-Reason busy; the
// pod is picked by infohash, so the client's own retry would come back to it,
// while the torrent's runner-up may have room. Nil when there is no other
// pod (an Environment location is one host) or the attempt got no answer:
// the client then gets the 503 and its Retry-After. Not for the seeder's
// store_unavailable: every pod asks the same store. failed: pods this request
// already failed on, left out too.
func (t *retryTransport) retryBusy(req *http.Request, rc *RetryContext, failed []string) (*http.Request, *http.Response) {
	cfg, err := rc.serviceConfig()
	if err != nil || cfg.EndpointsProvider != Kubernetes {
		return nil, nil
	}
	loc, err := rc.SvcLoc.GetFallback(cfg, rc.Src, append(failed, hostIP(req.URL.Host)), rc.Claims)
	if err != nil {
		return nil, nil
	}
	r := req.Clone(req.Context())
	r.URL.Host = fmt.Sprintf("%s:%d", loc.IP, loc.Ports.HTTP)
	resp, _, err := t.try(r, rc)
	logger := logrus.WithFields(logrus.Fields{
		"component": "retry",
		"infohash":  rc.Src.InfoHash,
		"path":      redactURL(rc.Src.Path),
	})
	if err != nil {
		logger.WithError(err).Warn("seeder busy, another pod failed")
		return nil, nil
	}
	logger.WithField("status", resp.StatusCode).Info("seeder busy, retried on another pod")
	return r, resp
}

// serviceConfig is the config of rc's edge, the token's role's own first.
func (rc *RetryContext) serviceConfig() (*ServiceConfig, error) {
	edgeType := rc.Src.GetEdgeType()
	role, _ := rc.Claims["role"].(string)
	cfg := rc.Cfg.GetMod(fmt.Sprintf("%s-%s", edgeType, role))
	if cfg == nil {
		cfg = rc.Cfg.GetMod(edgeType)
	}
	if cfg == nil {
		return nil, errors.New("no service config found")
	}
	return cfg, nil
}

// hostIP is host without its port.
func hostIP(host string) string {
	if ip, _, _ := net.SplitHostPort(host); ip != "" {
		return ip
	}
	return host
}

// errUpstreamEOF signals that a reconnect attempt discovered the stream was
// already fully delivered (retry offset == object size) — treat as clean EOF.
var errUpstreamEOF = errors.New("upstream stream already fully delivered")

// retryingReadCloser wraps an io.ReadCloser and transparently reconnects
// on retryable errors, resuming from the byte offset where the error occurred.
type retryingReadCloser struct {
	mu   sync.Mutex
	body io.ReadCloser
	// reconnectFn resumes at offset; samePod: it went back to the pod that
	// cut the stream.
	reconnectFn func(offset int64) (body io.ReadCloser, samePod bool, err error)
	bytesRead   int64
	expected    int64 // Content-Length of the original response, -1 if unknown
	maxRetries  int
	retryDelay  time.Duration
	retries     int
	logger      *logrus.Entry
	closed      bool
	// lastRead: when a read last returned bytes (at first, when the
	// response arrived). The retry's log line has the time since as idle:
	// a peer that vanished without a FIN or RST shows as the keepalive
	// bound, ~20 s with upstreamDialer's defaults.
	lastRead time.Time
}

func (r *retryingReadCloser) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return 0, io.ErrClosedPipe
	}

	n, err := r.body.Read(p)
	if n > 0 {
		r.bytesRead += int64(n)
		r.lastRead = time.Now()
	}
	if err == nil || err == io.EOF {
		return n, err
	}

	// Return partial data if we got some, retry on the next call.
	if n > 0 {
		return n, nil
	}

	// Check if error is retryable.
	if !isRetryableError(err) {
		return 0, err
	}

	// A dirty close after the full body was delivered is a clean EOF, not a
	// failure — retrying from bytesRead would ask for a range past the end
	// and could only ever fail with 416, killing an already-complete stream.
	if r.expected >= 0 && r.bytesRead >= r.expected {
		return 0, io.EOF
	}

	if r.retries >= r.maxRetries {
		r.logger.WithError(err).WithField("outcome", "exhausted").Warnf("upstream failed, retries exhausted (%d/%d)", r.retries, r.maxRetries)
		promRetryAttempts.WithLabelValues("exhausted", "").Inc()
		return 0, err
	}

	r.logger.WithError(err).WithField("bytesRead", r.bytesRead).WithField("retry", r.retries+1).
		WithField("idle", time.Since(r.lastRead).Seconds()).Warn("upstream connection lost, retrying")

	// Close the broken body.
	_ = r.body.Close()

	for {
		// Wait before retry.
		time.Sleep(r.retryDelay)

		// Reconnect.
		newBody, samePod, reconnErr := r.reconnectFn(r.bytesRead)
		r.retries++
		label := strconv.FormatBool(samePod)
		logger := r.logger.WithField("retry", r.retries).WithField("same_pod", samePod)
		if reconnErr == nil {
			r.body = newBody
			logger.WithField("outcome", "success").Info("retry reconnection successful")
			promRetryAttempts.WithLabelValues("success", label).Inc()
			break
		}
		if errors.Is(reconnErr, errUpstreamEOF) {
			logger.WithField("bytesRead", r.bytesRead).WithField("outcome", "eof").Info("retry found stream fully delivered, treating as EOF")
			promRetryAttempts.WithLabelValues("eof", label).Inc()
			return 0, io.EOF
		}
		logger.WithError(reconnErr).WithField("originalError", err.Error()).WithField("outcome", "failure").Warn("retry reconnection failed")
		promRetryAttempts.WithLabelValues("failure", label).Inc()
		// The pod that cut the stream did not take it back: the next
		// attempt, within the same budget, goes to another pod. Any other
		// failed attempt ends the stream, as does the client leaving.
		if !samePod || r.retries >= r.maxRetries || errors.Is(reconnErr, context.Canceled) {
			return 0, err // return original error
		}
	}

	// Read from the new body.
	n, err = r.body.Read(p)
	if n > 0 {
		r.bytesRead += int64(n)
		r.lastRead = time.Now()
	}
	return n, err
}

func (r *retryingReadCloser) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.body != nil {
		return r.body.Close()
	}
	return nil
}

// isRetryableError returns true for connection-level errors that indicate the
// upstream pod died, not application-level errors or normal completion.
func isRetryableError(err error) bool {
	if err == nil || err == io.EOF {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if err == io.ErrUnexpectedEOF {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) {
		return true
	}
	// Check for "connection reset by peer" in error string as fallback.
	msg := err.Error()
	if strings.Contains(msg, "connection reset") || strings.Contains(msg, "broken pipe") || strings.Contains(msg, "unexpected EOF") {
		return true
	}
	return false
}

// isDialError: the attempt got no connection — the pod is gone or not
// listening (refused, unreachable, connect timeout). Not a dial the client
// cut short by leaving: the pod may be fine.
func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial" && !errors.Is(err, context.Canceled)
}

// parseRange parses "bytes=start-end" or "bytes=start-" into start and end
// values. ok is false for anything without an absolute start — notably the
// suffix form "bytes=-N", whose real offset depends on the object size and
// must never be treated as start=0.
func parseRange(rangeHeader string) (start int64, end int64, hasEnd bool, ok bool) {
	rangeHeader = strings.TrimPrefix(rangeHeader, "bytes=")
	parts := strings.SplitN(rangeHeader, "-", 2)
	if len(parts) != 2 || parts[0] == "" {
		return 0, 0, false, false
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, false, false
	}
	if parts[1] != "" {
		end, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return 0, 0, false, false
		}
		hasEnd = true
	}
	return start, end, hasEnd, true
}

// parseContentRangeStart extracts the start offset from a
// "bytes <start>-<end>/<total>" Content-Range header.
func parseContentRangeStart(h string) (int64, bool) {
	h = strings.TrimPrefix(h, "bytes ")
	dash := strings.IndexByte(h, '-')
	if dash <= 0 {
		return 0, false
	}
	start, err := strconv.ParseInt(h[:dash], 10, 64)
	if err != nil {
		return 0, false
	}
	return start, true
}

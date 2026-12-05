package services

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/urfave/cli"
)

// fakeRestAPI is rest-api's GET /resource/<h> as the gate sees it. URL has no
// trailing "/", as the gate is given it; hits counts the requests that reached
// it, and last gives the request target and X-Token of the latest one.
type fakeRestAPI struct {
	*httptest.Server
	hits       atomic.Int32
	mu         sync.Mutex
	uri, token string
}

func newFakeRestAPI(t *testing.T, h http.HandlerFunc) *fakeRestAPI {
	t.Helper()
	f := &fakeRestAPI{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		f.mu.Lock()
		f.uri, f.token = r.RequestURI, r.Header.Get("X-Token")
		f.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeRestAPI) last() (uri, token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.uri, f.token
}

// restAnswer writes status and body, as rest-api answers.
func restAnswer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// TestPrivacyLookupClassification: rest-api's answers to an anonymous
// GET /resource/<h> become private, public or an error with the status the
// gate refuses with. Only 200 with the field and the two private codes
// of a 403 are answers; a ban, a missing torrent, an outage and anything
// unparsable are errors, never "public". The cause is fixed text and never
// carries the body.
func TestPrivacyLookupClassification(t *testing.T) {
	const h = harnessHash
	huge := `{"private":false,"pad":"` + strings.Repeat("x", 2<<20) + `"}`
	for _, c := range []struct {
		name       string
		status     int
		body       string
		wantPriv   bool
		wantStatus int    // 0: not an error
		wantCause  string // the refusal line's cause
	}{
		{"public", 200, `{"id":"x","private":false}`, false, 0, ""},
		{"private", 200, `{"private":true}`, true, 0, ""},
		{"refused private", 403, `{"error":"…","code":"private_torrent","reason":"sign_in"}`, true, 0, ""},
		{"store without key", 403, `{"code":"private_unavailable"}`, true, 0, ""},
		{"ban", 403, `{"error":"forbidden"}`, false, 403, "rest-api 403"},
		{"other code", 403, `{"code":"private_torrent_file"}`, false, 403, "rest-api 403"},
		{"not found", 404, `{"error":"not found"}`, false, 404, "rest-api 404"},
		{"server error", 500, `{}`, false, 503, "rest-api 500"},
		{"store outdated", 503, `{"code":"store_outdated"}`, false, 503, "rest-api 503"},
		{"no field", 200, `{"id":"x"}`, false, 503, "rest-api 200 without private"},
		{"null field", 200, `{"private":null}`, false, 503, "rest-api 200 without private"},
		{"garbage", 200, `not json`, false, 503, "rest-api bad body"},
		{"huge body", 200, huge, false, 503, "rest-api bad body"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeRestAPI(t, restAnswer(c.status, c.body))
			got, err := newPrivateGate(f.URL, time.Second, time.Minute).lookup(h)
			if c.wantStatus == 0 {
				if err != nil || got != c.wantPriv {
					t.Errorf("got (%v, %v), want (%v, nil)", got, err, c.wantPriv)
				}
			} else {
				checkLookupError(t, err, c.wantStatus, c.wantCause)
			}
			if uri, token := f.last(); uri != "/resource/"+h || token != "" {
				t.Errorf("request %q with X-Token %q, want /resource/%s without a token", uri, token, h)
			}
		})
	}

	t.Run("timeout", func(t *testing.T) {
		f := newFakeRestAPI(t, func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(200 * time.Millisecond)
			restAnswer(200, `{"private":false}`)(w, nil)
		})
		_, err := newPrivateGate(f.URL, 50*time.Millisecond, time.Minute).lookup(h)
		checkLookupError(t, err, 503, "rest-api unreachable")
	})
	t.Run("closed server", func(t *testing.T) {
		f := newFakeRestAPI(t, restAnswer(200, `{"private":false}`))
		f.Close()
		_, err := newPrivateGate(f.URL, time.Second, time.Minute).lookup(h)
		checkLookupError(t, err, 503, "rest-api unreachable")
	})
}

// checkLookupError: err is a *lookupError with status and, when cause is not
// "", that cause; a cause never carries a JSON body.
func checkLookupError(t *testing.T, err error, status int, cause string) {
	t.Helper()
	var le *lookupError
	if !errors.As(err, &le) {
		t.Fatalf("error %v (%T), want a *lookupError", err, err)
	}
	if le.status != status || (cause != "" && le.cause != cause) || strings.Contains(le.cause, "{") {
		t.Errorf("lookupError{%d, %q}, want status %d, cause %q, no body", le.status, le.cause, status, cause)
	}
}

// TestPrivacyCacheErrorTTL: during a rest-api outage a hash is asked once per
// error TTL, not on every viewer request, and the error expires instead of
// refusing the hash until the pod restarts; an answer is kept for good.
func TestPrivacyCacheErrorTTL(t *testing.T) {
	var failed atomic.Bool
	f := newFakeRestAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if failed.CompareAndSwap(false, true) {
			restAnswer(500, `{}`)(w, r)
			return
		}
		restAnswer(200, `{"private":false}`)(w, r)
	})
	g := newPrivateGate(f.URL, time.Second, 100*time.Millisecond)
	_, err1 := g.isPrivate(harnessHash)
	_, err2 := g.isPrivate(harnessHash)
	if err1 == nil || err2 == nil {
		t.Fatalf("errors %v, %v, want both (the second cached)", err1, err2)
	}
	if n := f.hits.Load(); n != 1 {
		t.Fatalf("rest-api asked %d times, want 1: the error is cached", n)
	}
	time.Sleep(150 * time.Millisecond)
	if p, err := g.isPrivate(harnessHash); p || err != nil {
		t.Fatalf("after the error TTL got (%v, %v), want (false, nil)", p, err)
	}
	if n := f.hits.Load(); n != 2 {
		t.Fatalf("rest-api asked %d times, want 2: the error expired", n)
	}
	time.Sleep(150 * time.Millisecond)
	if p, err := g.isPrivate(harnessHash); p || err != nil {
		t.Fatalf("cached answer (%v, %v), want (false, nil)", p, err)
	}
	if n := f.hits.Load(); n != 2 {
		t.Errorf("rest-api asked %d times, want 2: an answer does not expire", n)
	}
}

// TestPrivacyLookupOncePerHash: HLS segments of a new hash arrive in a burst;
// rest-api is asked once and every request gets its answer.
func TestPrivacyLookupOncePerHash(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f := newFakeRestAPI(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		<-release
		restAnswer(200, `{"private":true}`)(w, r)
	})
	g := newPrivateGate(f.URL, time.Second, time.Minute)
	const n = 50
	type result struct {
		p   bool
		err error
	}
	results := make(chan result, n)
	for range n {
		go func() {
			p, err := g.isPrivate(harnessHash)
			results <- result{p, err}
		}()
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the lookup never reached rest-api")
	}
	// The lookup is in flight; let the rest of the burst reach isPrivate. Were
	// each one to ask, its request would wait here too and count.
	time.Sleep(50 * time.Millisecond)
	close(release)
	for range n {
		if r := <-results; !r.p || r.err != nil {
			t.Errorf("got (%v, %v), want (true, nil)", r.p, r.err)
		}
	}
	if got := f.hits.Load(); got != 1 {
		t.Errorf("rest-api asked %d times, want 1", got)
	}
}

// gateCounts reads webtor_http_proxy_private_gate_total for every outcome.
func gateCounts(t *testing.T) map[string]float64 {
	t.Helper()
	m := map[string]float64{}
	for _, o := range gateOutcomes {
		m[o] = counterValue(t, promPrivateGate.WithLabelValues(o))
	}
	return m
}

// checkCounted: since before, the count of outcome rose by one and no other
// moved: a request counts once, under its own outcome.
func checkCounted(t *testing.T, before map[string]float64, outcome string) {
	t.Helper()
	for o, n := range gateCounts(t) {
		want := before[o]
		if o == outcome {
			want++
		}
		if n != want {
			t.Errorf("private_gate_total{outcome=%q} %v, want %v", o, n, want)
		}
	}
}

// TestGateMatrix: rest-api's three kinds of answer × tokens. A private torrent needs a token bound to its hash that carries a uid,
// with no exception for role=vault or internal; a public one passes any
// token; a failed lookup refuses every token with the lookup's status. The
// gate is the same on every edge (edges: TestGateWiring); every answer of
// rest-api: TestPrivacyLookupClassification; every outcome through proxyHTTP:
// TestGateEveryOutcome.
func TestGateMatrix(t *testing.T) {
	const h, uid = harnessHash, harnessUid
	other := strings.Repeat("ab", 20)
	tokens := map[string]jwt.MapClaims{
		"none":        {},
		"bound":       {"hash": h},
		"uid only":    {"uid": uid},
		"bound+uid":   {"hash": h, "uid": uid},
		"other+uid":   {"hash": other, "uid": uid},
		"vault bound": {"hash": h, "role": "vault"},
		"internal":    {"internal": true},
		"grace":       {"kind": "grace", "hash": h, "uid": uid},
	}
	privateOutcome := map[string]string{"none": "unbound", "bound": "no_uid", "uid only": "unbound",
		"bound+uid": "allowed", "other+uid": "unbound", "vault bound": "no_uid", "internal": "unbound", "grace": "allowed"}
	responses := []struct {
		name, body string
		status     int
		private    bool
		errStatus  int
		cause      string
	}{
		{"public", `{"private":false}`, 200, false, 0, ""},
		{"private", `{"private":true}`, 200, true, 0, ""},
		{"down", `{}`, 500, false, 503, "rest-api 500"},
	}
	for _, resp := range responses {
		f := newFakeRestAPI(t, restAnswer(resp.status, resp.body))
		for name, claims := range tokens {
			want, wantStatus := privateOutcome[name], 0
			switch {
			case resp.errStatus != 0:
				want = gateLookupError
			case !resp.private:
				want = gatePublic
			}
			switch want {
			case gatePublic, gateAllowed:
			case gateLookupError:
				wantStatus = resp.errStatus
			default:
				wantStatus = http.StatusForbidden
			}
			before := gateCounts(t)
			v := newPrivateGate(f.URL, time.Second, time.Minute).check(claims, &Source{Type: "default", InfoHash: h})
			if v != (gateVerdict{want, resp.cause, wantStatus}) {
				t.Errorf("%s, %s: %+v, want {%s %q %d}", resp.name, name, v, want, resp.cause, wantStatus)
			}
			checkCounted(t, before, want)
		}
	}
}

// TestGateHashSpelling: an upper-case hash is asked of rest-api in lower case
// and shares its cache entry with the lower-case spelling; a short hex, which
// the URL parser lets through, is malformed_hash without asking rest-api.
func TestGateHashSpelling(t *testing.T) {
	f := newFakeRestAPI(t, restAnswer(200, `{"private":true}`))
	g := newPrivateGate(f.URL, time.Second, time.Minute)
	claims := jwt.MapClaims{"hash": harnessHash, "uid": harnessUid}
	if v := g.check(claims, &Source{InfoHash: strings.ToUpper(harnessHash)}); v.outcome != gateAllowed {
		t.Errorf("upper-case hash: %+v, want allowed", v)
	}
	if uri, _ := f.last(); uri != "/resource/"+harnessHash {
		t.Errorf("rest-api asked for %q, want /resource/%s", uri, harnessHash)
	}
	if v := g.check(claims, &Source{InfoHash: harnessHash}); v.outcome != gateAllowed {
		t.Errorf("lower-case hash: %+v, want allowed", v)
	}
	if n := f.hits.Load(); n != 1 {
		t.Errorf("rest-api asked %d times, want 1: both spellings are one entry", n)
	}
	if v := g.check(claims, &Source{InfoHash: harnessHash[:39]}); v.outcome != gateMalformedHash || v.status != http.StatusForbidden {
		t.Errorf("39 hex: %+v, want malformed_hash 403", v)
	}
	if n := f.hits.Load(); n != 1 {
		t.Errorf("rest-api asked %d times, want 1: a malformed hash is not looked up", n)
	}
}

// TestGateLookupPanic: an error that is no answer of rest-api's (lazymap's
// PanicError for a panic in the lookup) refuses as an outage does and never
// reads as public.
func TestGateLookupPanic(t *testing.T) {
	g := newPrivateGate("http://rest-api.invalid", time.Second, time.Minute)
	g.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { panic("lookup bug") })
	v := g.check(jwt.MapClaims{"hash": harnessHash, "uid": harnessUid}, &Source{InfoHash: harnessHash})
	if v != (gateVerdict{gateLookupError, "lookup failed", http.StatusServiceUnavailable}) {
		t.Errorf("%+v, want {lookup_error \"lookup failed\" 503}", v)
	}
}

// TestNewPrivateGateFromFlags: the gate is on wherever REST_API_SERVICE_HOST
// is set and asks rest-api there, port 80 unless given; off without it. An
// API secret without it refuses to start: tokens would be checked and a
// private torrent served on any of them. The outcome series exist from the
// start.
func TestNewPrivateGateFromFlags(t *testing.T) {
	for _, k := range []string{"REST_API_SERVICE_HOST", "REST_API_SERVICE_PORT", "API_SECRET"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	newGate := func(t *testing.T, args ...string) (*PrivateGate, error) {
		t.Helper()
		var gate *PrivateGate
		var gateErr error
		app := cli.NewApp()
		app.Flags = RegisterPrivateGateFlags(RegisterAPIFlags(nil))
		app.Action = func(c *cli.Context) error {
			gate, gateErr = NewPrivateGate(c)
			return nil
		}
		if err := app.Run(append([]string{"torrent-http-proxy"}, args...)); err != nil {
			t.Fatal(err)
		}
		return gate, gateErr
	}

	t.Run("off", func(t *testing.T) {
		if gate, err := newGate(t); gate != nil || err != nil {
			t.Errorf("got (%v, %v), want (nil, nil)", gate, err)
		}
	})
	t.Run("secret without rest-api", func(t *testing.T) {
		gate, err := newGate(t, "--api-secret", "s")
		if gate != nil || err == nil || !strings.Contains(err.Error(), "REST_API_SERVICE_HOST") {
			t.Errorf("got (%v, %v), want an error naming REST_API_SERVICE_HOST", gate, err)
		}
	})
	t.Run("default port", func(t *testing.T) {
		t.Setenv("REST_API_SERVICE_HOST", "rest-api.invalid")
		promPrivateGate.Reset()
		gate, err := newGate(t)
		if err != nil || gate == nil {
			t.Fatalf("got (%v, %v), want a gate", gate, err)
		}
		if gate.url != "http://rest-api.invalid:80" {
			t.Errorf("gate on %q, want http://rest-api.invalid:80", gate.url)
		}
		mfs, err := prometheus.DefaultGatherer.Gather()
		if err != nil {
			t.Fatal(err)
		}
		series := map[string]float64{}
		for _, mf := range mfs {
			if mf.GetName() != "webtor_http_proxy_private_gate_total" {
				continue
			}
			for _, m := range mf.GetMetric() {
				for _, l := range m.GetLabel() {
					series[l.GetValue()] = m.GetCounter().GetValue()
				}
			}
		}
		for _, o := range gateOutcomes {
			if n, ok := series[o]; !ok || n != 0 {
				t.Errorf("private_gate_total{outcome=%q}: %v present %v, want present at 0", o, n, ok)
			}
		}
	})
	t.Run("prod", func(t *testing.T) {
		t.Setenv("REST_API_SERVICE_HOST", "rest-api.invalid")
		t.Setenv("REST_API_SERVICE_PORT", "8096")
		// With an API secret, as on prod: a host set, the secret refuses nothing.
		gate, err := newGate(t, "--api-secret", "s")
		if err != nil || gate == nil {
			t.Fatalf("got (%v, %v), want a gate", gate, err)
		}
		if gate.url != "http://rest-api.invalid:8096" {
			t.Errorf("gate on %q, want http://rest-api.invalid:8096", gate.url)
		}
	})
}

// Upload IDs: kind 0 (a user's upload), kind 1 and kind f.
const (
	uploadKind0 = "9c5db5752b7c0123456789abcdef0123456789ab"
	uploadKind1 = "9c5db5752b7c1123456789abcdef0123456789ab"
	uploadKindF = "9c5db5752b7cf123456789abcdef0123456789ab"
)

// TestGateUploads: a class ID is decided by the ID, rest-api never asked;
// kind 0 is private, internal stands for uid on kind 0 only.
func TestGateUploads(t *testing.T) {
	// Asked, rest-api would make every class ID public: a wrong outcome and a hit.
	f := newFakeRestAPI(t, restAnswer(200, `{"private":false}`))
	b0 := func(kv ...any) jwt.MapClaims {
		c := jwt.MapClaims{"hash": uploadKind0}
		for i := 0; i < len(kv); i += 2 {
			c[kv[i].(string)] = kv[i+1]
		}
		return c
	}
	g := newPrivateGate(f.URL, time.Second, time.Minute)
	for _, c := range []struct {
		name, id, outcome string
		claims            jwt.MapClaims
		status            int
	}{
		{"kind 0, no hash", uploadKind0, gateUnbound, jwt.MapClaims{"uid": harnessUid}, 403},
		{"kind 0, internal unbound", uploadKind0, gateUnbound, jwt.MapClaims{"internal": true}, 403},
		{"kind 0, bound, no uid", uploadKind0, gateNoUid, b0(), 403},
		{"kind 0, bound+uid", uploadKind0, gateAllowed, b0("uid", harnessUid), 0},
		{"kind 0, rest-api manifest", uploadKind0, gateAllowed, b0("internal", true), 0},
		{"kind 0, web-ui delete", uploadKind0, gateAllowed, b0("internal", true, "up", "add", "lim", 1.0), 0},
		{"kind 0, web-ui write", uploadKind0, gateAllowed, b0("uid", harnessUid, "up", "new", "lim", 1.0), 0},
		{"vault+uid", uploadKind0, gateAllowed, b0("role", "vault", "uid", harnessUid), 0},
		{"vault, no uid", uploadKind0, gateNoUid, b0("role", "vault"), 403},
		{"kind 0 upper", strings.ToUpper(uploadKind0), gateAllowed, b0("uid", harnessUid), 0},
		{"kind 1, any", uploadKind1, gatePublic, jwt.MapClaims{}, 0},
		{"kind f, other hash", uploadKindF, gatePublic, b0(), 0},
		{"kind A", "9c5db5752b7cA123456789abcdef0123456789ab", gatePublic, jwt.MapClaims{}, 0},
	} {
		before := gateCounts(t)
		if v := g.check(c.claims, &Source{InfoHash: c.id}); v != (gateVerdict{outcome: c.outcome, status: c.status}) {
			t.Errorf("%s: %+v, want {%s  %d}", c.name, v, c.outcome, c.status)
		}
		checkCounted(t, before, c.outcome)
	}
	if n := f.hits.Load(); n != 0 {
		t.Errorf("rest-api asked %d times, want 0", n)
	}
	// Private torrent, internal without uid: no_uid as before.
	p := newFakeRestAPI(t, restAnswer(200, `{"private":true}`))
	v := newPrivateGate(p.URL, time.Second, time.Minute).check(jwt.MapClaims{"hash": harnessHash, "internal": true}, &Source{InfoHash: harnessHash})
	if v != (gateVerdict{gateNoUid, "", http.StatusForbidden}) {
		t.Errorf("private torrent, internal: %+v, want {no_uid  403}", v)
	}
}

// TestGateUploadInternalMustBeBool: only a JSON true stands for a uid; any
// other value of internal is no_uid on kind 0.
func TestGateUploadInternalMustBeBool(t *testing.T) {
	f := newFakeRestAPI(t, restAnswer(200, `{"private":false}`))
	g := newPrivateGate(f.URL, time.Second, time.Minute)
	for _, internal := range []any{"true", 1.0} {
		v := g.check(jwt.MapClaims{"hash": uploadKind0, "internal": internal}, &Source{InfoHash: uploadKind0})
		if v != (gateVerdict{gateNoUid, "", http.StatusForbidden}) {
			t.Errorf("internal %#v: %+v, want {no_uid  403}", internal, v)
		}
	}
}

// TestGateUploadIgnoresRestAPIOutage: rest-api down leaves the class as it
// is; a torrent is lookup_error as before.
func TestGateUploadIgnoresRestAPIOutage(t *testing.T) {
	f := newFakeRestAPI(t, restAnswer(500, `{}`))
	g := newPrivateGate(f.URL, time.Second, time.Minute)
	for _, c := range []struct {
		name   string
		id     string
		claims jwt.MapClaims
		want   gateVerdict
	}{
		{"kind 0", uploadKind0, jwt.MapClaims{"hash": uploadKind0, "uid": harnessUid}, gateVerdict{outcome: gateAllowed}},
		{"kind 1", uploadKind1, jwt.MapClaims{}, gateVerdict{outcome: gatePublic}},
		{"torrent", harnessHash, jwt.MapClaims{"hash": harnessHash, "uid": harnessUid}, gateVerdict{gateLookupError, "rest-api 500", http.StatusServiceUnavailable}},
	} {
		if v := g.check(c.claims, &Source{InfoHash: c.id}); v != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, v, c.want)
		}
	}
	if n := f.hits.Load(); n != 1 {
		t.Errorf("rest-api asked %d times, want 1: the torrent only", n)
	}
}

// TestGateLinkDoorPublic: rest-api answers 403 link_door for a link whose
// source host is closed. A link is never private and link-seeder answers that
// denial itself (424 off), so an ID of the links class is public; a torrent
// with the same answer stays a lookup_error 403, as a ban.
func TestGateLinkDoorPublic(t *testing.T) {
	f := newFakeRestAPI(t, restAnswer(403, `{"error":"…","code":"link_door"}`))
	for _, c := range []struct {
		name, id string
		want     gateVerdict
	}{
		{"link", linkTestID, gateVerdict{outcome: gatePublic}},
		{"torrent", harnessHash, gateVerdict{gateLookupError, "rest-api 403", http.StatusForbidden}},
	} {
		before := gateCounts(t)
		if v := newPrivateGate(f.URL, time.Second, time.Minute).check(jwt.MapClaims{}, &Source{InfoHash: c.id}); v != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, v, c.want)
		}
		checkCounted(t, before, c.want.outcome)
	}
}

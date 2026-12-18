package services

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

// Session stats shared by every pod through Redis, the way the limiter's
// balance is (hybrid_bucket.go). Once a second each pod writes, in one
// pipeline, a snapshot of each of its entries, idle ones too, all in one
// string key of its own (a JSON object by key digest), and adds its id to the
// set of pods. Then it reads the set and, in one MGET, the other pods' keys,
// and keeps the snapshots of the keys its open streams watch. Each stream
// takes its key's snapshots from that read on its own tick, keeps a ring per
// other pod, takes each one's event as it takes its own pod's, and adds them
// up (mergeStatsEvents). Neither a stream's tick nor the content path
// (acquire, release, Write) calls Redis.
//
// Cost: at most 4 commands a pod a second (SET and SADD; SMEMBERS and MGET,
// only while a stream is open on it), ~12 for 3 pods, whatever the number of
// entries and streams (TestSharedStatsCommandsPerTick), plus an SREM after a
// pod is gone. A hash per key and a field per pod, the first layout (never
// deployed), would have taken ~1600–2000 a second at 2026-12-18's counts (2
// commands an entry and 1 a watched key; 771 entries, max 819 in 7 days;
// 331 streams, max 377), as much again as the limiter. Bytes: ~110–160 a
// snapshot (TestSharedStatsSnapshotSize, synthetic: 113 idle unlimited, 147
// limited, 157 heavy), so at ~260 entries a pod writes 30–40 KB a second
// and reads the other two pods' 60–80 KB; at the 2000 cap up to ~300 KB and
// ~600 KB.

const (
	// Every key carries the hash tag {p}, so that the one MGET of all the
	// pods' keys names one slot under Redis Cluster too. Dragonfly and a
	// plain Redis ignore it.
	sessionStatsPodsKey   = "session-stats:{p}"  // the set of pod ids
	sessionStatsPodPrefix = "session-stats:{p}:" // + a pod's id: its snapshots
	// A pod's key outlives its last publish by this much.
	sessionStatsSharedTTL = 5 * time.Second
	// Entries one publish writes at most; more are left out and counted.
	// ~260 a pod, 50000 the map's cap.
	sessionStatsPublishMax = 2000
	// The context deadline of each Redis call: a publish, and each of a
	// fetch's (SMEMBERS, MGET, SREM). It bounds the pool wait, the dial and
	// the retries, not the wait for a reply: thp's client leaves
	// ContextTimeoutEnabled off, so a reply is awaited for its ReadTimeout
	// (30 s). A Redis that hangs holds the pod's publish and fetch that long;
	// the streams go on, see the fetch go stale, and fall back to their own
	// pod within sessionStatsRemoteMisses ticks. One deadline per call: a
	// call after a reply slower than this would fail at once on the deadline
	// that reply spent (TestSharedStatsSlowRepliesStillRead).
	sessionStatsRedisTimeout = 300 * time.Millisecond
	// A pod's snapshot that has not advanced in this many reads in a row
	// reads as nothing: the pod stopped publishing it, or is gone. Not one:
	// publisher and reader tick apart, so a read can land just before the
	// publish it would have seen, and the next one sees two.
	sessionStatsRemoteMisses = 3
)

var (
	promSessionStatsRedisCalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "webtor_http_proxy_session_stats_redis_calls_total",
		Help: "HTTP Proxy session stats Redis calls (publish: one pipeline, read: SMEMBERS and MGET; each once a second), by result (ok, error)",
	}, []string{"op", "result"})
	promSessionStatsUnpublished = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "webtor_http_proxy_session_stats_unpublished_total",
		Help: "HTTP Proxy session stats entries left out of a publish at its cap",
	})
)

func init() {
	prometheus.MustRegister(promSessionStatsRedisCalls, promSessionStatsUnpublished)
}

type sharedStats struct {
	rc redis.UniversalClient
	// self is this pod's id, in the set and in its key's name: random, so
	// the old and the new pod of a node in a rollout have one each.
	self       string
	maxPublish int
	warned     atomic.Int64 // unix ns of the last warning

	mu      sync.Mutex
	watched map[string]int // key digest → this pod's open streams on it
	// fetched is the last read: other pod's id → its snapshots of the
	// watched keys, by key digest; every pod whose key was read is in it.
	// nil: none yet, or it failed.
	fetched map[string]map[string]statsSnapshot
}

func newSharedStats(rc redis.UniversalClient, self string) *sharedStats {
	return &sharedStats{rc: rc, self: self, maxPublish: sessionStatsPublishMax, watched: make(map[string]int)}
}

// result counts a Redis pipeline, and warns of a failed one at most once a
// minute: with Redis down every pod fails twice a second.
func (sh *sharedStats) result(op string, err error) {
	if err == nil {
		promSessionStatsRedisCalls.WithLabelValues(op, "ok").Inc()
		return
	}
	promSessionStatsRedisCalls.WithLabelValues(op, "error").Inc()
	now := time.Now().UnixNano()
	last := sh.warned.Load()
	if now-last < int64(time.Minute) || !sh.warned.CompareAndSwap(last, now) {
		return
	}
	logrus.WithError(err).WithField("op", op).Warn("session stats Redis call failed, streams report this pod's traffic only")
}

// sessionStatsDigest names k in a pod's snapshots. A digest of the parts
// quoted, so that no sessionID or domain (the token's: either may hold ':')
// spells another key's, and no session in clear.
func sessionStatsDigest(k sessionStatsKey) string {
	sum := sha1.Sum(fmt.Appendf(nil, "%q%q%q", k.sessionID, k.domain, k.infoHash))
	return hex.EncodeToString(sum[:])
}

func sessionStatsPodKey(pod string) string {
	return sessionStatsPodPrefix + pod
}

// statsSnapshot is a statsSample as other pods read it. At is ns since the
// publisher's epoch: compared only with the same pod's.
type statsSnapshot struct {
	Inc         uint64 `json:"i"`
	At          int64  `json:"t"`
	Bytes       int64  `json:"b"`
	Wait        int64  `json:"w"`
	LimitedOpen int64  `json:"l"`
	Ends        int64  `json:"e"`
	Conns       int64  `json:"c"`
	Rate        string `json:"r,omitempty"`
}

func (p statsSnapshot) sample() statsSample {
	return statsSample{
		at:          p.At,
		inc:         p.Inc,
		statsTotals: statsTotals{ends: p.Ends, bytes: p.Bytes, wait: p.Wait, limitedOpen: p.LimitedOpen},
		conns:       p.Conns,
		rate:        p.Rate,
	}
}

// syncer publishes and fetches every tick until Close. Close does not wait
// for it: a call on a Redis that does not answer would hold the shutdown for
// the client's ReadTimeout.
func (s *SessionStats) syncer(tick <-chan time.Time, stopTick func()) {
	defer stopTick()
	for {
		select {
		case <-tick:
			s.publish()
			s.fetch()
		case <-s.stop:
			return
		}
	}
}

// publish writes a snapshot of every entry, up to maxPublish, into this
// pod's key, and its id into the set: one pipeline of two commands. Idle
// entries too (an entry lives sessionStatsIdleTTL after its last request): a
// stream then has a baseline of another pod's quiet entry, and sees the first
// request there after a pause however short.
func (s *SessionStats) publish() {
	// s.mu is taken by every counted response (open): it is held over the
	// entries copied, at most maxPublish, not over a map at its cap.
	//
	// ponytail: above the cap the map's order picks the entries, another set
	// every tick, so no key is reliably shared (a reader needs its snapshots
	// in a row); publish the oldest (lowest id) if the cap is ever reached,
	// at the price of the whole map walked under s.mu.
	s.mu.Lock()
	n := min(len(s.entries), s.shared.maxPublish)
	left := len(s.entries) - n
	keys := make([]sessionStatsKey, 0, n)
	entries := make([]*sessionStatsEntry, 0, n)
	for k, e := range s.entries {
		if len(entries) == n {
			break
		}
		keys = append(keys, k)
		entries = append(entries, e)
	}
	s.mu.Unlock()
	promSessionStatsUnpublished.Add(float64(left))
	if n == 0 {
		return
	}
	snaps := make(map[string]statsSnapshot, n)
	for i, e := range entries {
		x := s.sampleEntry(e)
		snaps[sessionStatsDigest(keys[i])] = statsSnapshot{
			Inc: e.id, At: x.at, Bytes: x.bytes, Wait: x.wait, LimitedOpen: x.limitedOpen,
			Ends: x.ends, Conns: x.conns, Rate: x.rate,
		}
	}
	b, _ := json.Marshal(snaps)
	ctx, cancel := context.WithTimeout(context.Background(), sessionStatsRedisTimeout)
	defer cancel()
	pipe := s.shared.rc.Pipeline()
	// The key before the id: a pod a reader finds in the set has its key.
	pipe.Set(ctx, sessionStatsPodKey(s.shared.self), b, sessionStatsSharedTTL)
	pipe.SAdd(ctx, sessionStatsPodsKey, s.shared.self)
	_, err := pipe.Exec(ctx)
	s.shared.result("publish", err)
}

// fetch reads the other pods' snapshots of every key a stream on this pod
// watches, for the streams to take on their ticks. Each pod's key is parsed
// once here; a stream's tick only looks its key up.
func (s *SessionStats) fetch() {
	sh := s.shared
	sh.mu.Lock()
	keys := slices.Collect(maps.Keys(sh.watched))
	sh.mu.Unlock()
	got := make(map[string]map[string]statsSnapshot)
	if len(keys) > 0 {
		blobs, err := sh.others()
		sh.result("read", err)
		if err != nil {
			got = nil
		}
		for pod, blob := range blobs {
			var snaps map[string]statsSnapshot
			if json.Unmarshal([]byte(blob), &snaps) != nil {
				continue
			}
			got[pod] = make(map[string]statsSnapshot)
			for _, k := range keys {
				if p, ok := snaps[k]; ok {
					got[pod][k] = p
				}
			}
		}
	}
	sh.mu.Lock()
	sh.fetched = got
	sh.mu.Unlock()
}

// others reads every other pod's key, by pod id: SMEMBERS, then one MGET of
// its members, two round trips (simpler than pipelining the MGET of the last
// read's members, which sees a new pod a tick late), each with its own
// deadline (see sessionStatsRedisTimeout). A member whose key is gone (the
// pod died and its key expired) leaves the set, best effort: one left is
// tried again on the next read, and a live pod removed by mistake adds
// itself back on its next publish.
func (sh *sharedStats) others() (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), sessionStatsRedisTimeout)
	defer cancel()
	pods, err := sh.rc.SMembers(ctx, sessionStatsPodsKey).Result()
	if err != nil {
		return nil, err
	}
	// This pod's own entries are sampled from memory.
	pods = slices.DeleteFunc(pods, func(p string) bool { return p == sh.self })
	if len(pods) == 0 {
		return nil, nil
	}
	keys := make([]string, len(pods))
	for i, p := range pods {
		keys[i] = sessionStatsPodKey(p)
	}
	ctx, cancel = context.WithTimeout(context.Background(), sessionStatsRedisTimeout)
	defer cancel()
	vals, err := sh.rc.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	blobs := make(map[string]string, len(pods))
	var gone []any
	for i, v := range vals {
		if b, ok := v.(string); ok {
			blobs[pods[i]] = b
		} else {
			gone = append(gone, pods[i])
		}
	}
	if len(gone) > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), sessionStatsRedisTimeout)
		defer cancel()
		_ = sh.rc.SRem(ctx, sessionStatsPodsKey, gone...).Err()
	}
	return blobs, nil
}

// statsReader is one stream's state between ticks: its own pod's ring and,
// with Redis, a ring per other pod.
type statsReader struct {
	stats   *SessionStats
	key     sessionStatsKey
	ring    *statsRing
	digest  string
	sources map[string]*remoteSource // by pod id
}

// remoteSource is one other pod's snapshots of the key, as one stream read
// them.
type remoteSource struct {
	ring   *statsRing
	misses int // reads in a row its snapshot did not advance
}

// newStatsReader starts a stream's reading of k; close ends it.
func (s *SessionStats) newStatsReader(k sessionStatsKey) *statsReader {
	rd := &statsReader{stats: s, key: k, ring: newStatsRing(sessionStatsWindowSec + 1)}
	if sh := s.shared; sh != nil {
		rd.digest = sessionStatsDigest(k)
		sh.mu.Lock()
		sh.watched[rd.digest]++
		sh.mu.Unlock()
	}
	return rd
}

func (rd *statsReader) close() {
	sh := rd.stats.shared
	if sh == nil {
		return
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.watched[rd.digest]--; sh.watched[rd.digest] <= 0 {
		delete(sh.watched, rd.digest)
	}
}

// next is the stream's next event: its own pod's, and every other pod's
// added in.
func (rd *statsReader) next() sessionStatsEvent {
	rd.ring.push(rd.stats.sample(rd.key))
	ev := rd.ring.event()
	if rd.stats.shared == nil {
		return ev
	}
	return mergeStatsEvents(ev, rd.remote())
}

// remote takes the other pods' snapshots of the key from the pod's last
// fetch and returns an event for each that has something to say. After a
// failed fetch it returns none, so the stream answers with its own pod's
// counts. It never waits for Redis.
func (rd *statsReader) remote() []sessionStatsEvent {
	sh := rd.stats.shared
	sh.mu.Lock()
	fetched := sh.fetched
	sh.mu.Unlock()
	if fetched == nil {
		// A failed read is a miss of every pod, as a hung one is (a stale
		// fetch): past sessionStatsRemoteMisses a pod's ring starts afresh,
		// and its speed is never averaged over the outage.
		for _, src := range rd.sources {
			src.misses++
		}
		return nil
	}
	var evs []sessionStatsEvent
	sources := make(map[string]*remoteSource, len(fetched))
	for _, pod := range slices.Sorted(maps.Keys(fetched)) {
		src := rd.sources[pod]
		p, ok := fetched[pod][rd.digest]
		var x statsSample
		switch {
		case ok:
			if src == nil {
				src = &remoteSource{ring: newStatsRing(sessionStatsWindowSec + 1)}
			}
			x = p.sample()
		case src == nil:
			continue
		default:
			// The pod's key was read without this key's snapshot: its entry
			// was dropped (or left out at the cap). Its last snapshot again,
			// not advanced: a miss, nothing past the misses, and an entry
			// made anew before them is read over the kept ring, whose zeroed
			// totals are exact (the dropped one was idle 60 s), as this
			// pod's own ring reads it.
			x = src.ring.samples[len(src.ring.samples)-1]
		}
		sources[pod] = src
		if ev, ok := src.read(x); ok {
			evs = append(evs, ev)
		}
	}
	// A pod whose key is gone (it died, its key expired) is forgotten.
	rd.sources = sources
	return evs
}

// read takes a pod's latest snapshot; ok is false when it has nothing to
// say. A pod says something once its snapshot has advanced in this stream's
// reads: one a pod left behind when it went never does. A snapshot that
// has not advanced adds no sample, and its event says what the last one did
// but active, which is only what is open: no request has ended since, as far
// as this stream knows. Not advanced sessionStatsRemoteMisses times in a
// row, the pod reads as nothing; when it advances again its ring starts
// afresh.
//
// ponytail: so the first request of a new entry on another pod (the key's
// first there, or the first after sessionStatsIdleTTL of quiet), over before
// that pod's next publish, is not seen; the snapshot would need the entry's
// birth to place it.
func (src *remoteSource) read(x statsSample) (sessionStatsEvent, bool) {
	r := src.ring
	if n := len(r.samples); n > 0 && x.inc == r.samples[n-1].inc && x.at <= r.samples[n-1].at {
		src.misses++
		if n < 2 || src.misses >= sessionStatsRemoteMisses {
			return sessionStatsEvent{}, false
		}
		ev := r.event()
		ev.Active = r.samples[n-1].conns > 0
		return ev, true
	}
	if src.misses >= sessionStatsRemoteMisses {
		r = newStatsRing(sessionStatsWindowSec + 1)
		src.ring = r
	}
	src.misses = 0
	r.push(x)
	if len(r.samples) < 2 {
		return sessionStatsEvent{}, false
	}
	return r.event(), true
}

// mergeStatsEvents adds other pods' events of a key to this pod's: the bytes
// and the open requests of the session on every pod are the viewer's, so
// bytes_per_sec and conns add up, and active is any pod's.
//
// rate is the one of the session's latest request, as near as a pod can
// tell: no pod knows which one saw it, and a session's requests carry its
// tier's rate on every pod but across a change of tier. So this pod's while
// it is active, else the first active other pod's (pod id order) that has
// one, else this pod's, else the first other pod's. An entry keeps its last
// rate the 60 s it lives idle: after a downgrade, the stream's idle pod must
// not say 50M while the pod serving the viewer binds at 5M (web-ui would
// read the use of the plan as a tenth and show no "limited by your plan").
//
// throttled is absent when it is on every pod (no limited request open in
// the window anywhere), else the sum of those present, clamped to 1. It is
// what event says over one pod's requests: the limiter wait of all the key's
// requests, summed, over the window's wall time. Each pod's is its own wait
// over a window of the same length, so the sum is all the key's wait over
// the window; a pod that says nothing had no limited request open, so no
// wait. Each pod's is clamped to 1 already, and a sum with a 1 in it clamps
// to 1 anyway, so the sum of the clamped is the clamped sum. The pods share
// the session's bucket in Redis, so as on one pod, N requests held together
// read 1 at 1/N of the window whatever pods they are on.
func mergeStatsEvents(ev sessionStatsEvent, others []sessionStatsEvent) sessionStatsEvent {
	var th float64
	throttled := ev.Throttled != nil
	if throttled {
		th = *ev.Throttled
	}
	activeRate := ev.Active && ev.Rate != ""
	for _, o := range others {
		ev.BytesPerSec += o.BytesPerSec
		ev.Conns += o.Conns
		ev.Active = ev.Active || o.Active
		if o.Rate != "" && (ev.Rate == "" || !activeRate && o.Active) {
			ev.Rate, activeRate = o.Rate, o.Active
		}
		if o.Throttled != nil {
			throttled = true
			th += *o.Throttled
		}
	}
	if throttled {
		th = min(th, 1)
		ev.Throttled = &th
	}
	return ev
}

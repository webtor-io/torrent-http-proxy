package services

import (
	"context"
	"encoding/json"
	"flag"
	"math"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
)

// sharedPod is one thp pod's SessionStats on a fake clock, with its own
// client to the Redis every pod shares. Its syncer does not run: tests
// publish and fetch by hand.
func sharedPod(t *testing.T, addr, self string) (*SessionStats, *fakeClock) {
	t.Helper()
	s, clk := newTestSessionStats(t)
	rc := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rc.Close() })
	s.shared = newSharedStats(rc, self)
	return s, clk
}

// twoPods is pods A and B on one Redis and a stream of B's on k.
type twoPods struct {
	mr     *miniredis.Miniredis
	a, b   *SessionStats
	ca, cb *fakeClock
	rd     *statsReader
}

func newTwoPods(t *testing.T, k sessionStatsKey) *twoPods {
	t.Helper()
	mr := miniredis.RunT(t)
	a, ca := sharedPod(t, mr.Addr(), "pod-a")
	b, cb := sharedPod(t, mr.Addr(), "pod-b")
	rd := b.newStatsReader(k)
	t.Cleanup(rd.close)
	return &twoPods{mr: mr, a: a, b: b, ca: ca, cb: cb, rd: rd}
}

// sync is one second of both pods: clocks, publishes, B's fetch.
func (p *twoPods) sync() {
	p.ca.Advance(time.Second)
	p.cb.Advance(time.Second)
	p.a.publish()
	p.b.publish()
	p.b.fetch()
}

// tick is sync and the stream's next event.
func (p *twoPods) tick() sessionStatsEvent {
	p.sync()
	return p.rd.next()
}

// published is pod's snapshots in Redis by key digest: nil when its key is
// not there.
func published(t *testing.T, mr *miniredis.Miniredis, pod string) map[string]statsSnapshot {
	t.Helper()
	b, err := mr.Get(sessionStatsPodKey(pod))
	if err != nil {
		return nil
	}
	var snaps map[string]statsSnapshot
	if err := json.Unmarshal([]byte(b), &snaps); err != nil {
		t.Fatal(err)
	}
	return snaps
}

func throttledOf(ev sessionStatsEvent) float64 {
	if ev.Throttled == nil {
		return -1
	}
	return *ev.Throttled
}

// A viewer's request served on A is in a stream on B: its bytes, its open
// request, its end, its rate and its limiter wait. Another session, domain
// or torrent on B sees none of it.
func TestSharedStatsOtherPodsTraffic(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	others := []*statsReader{
		p.b.newStatsReader(statsKey("s2", harnessHash)),
		p.b.newStatsReader(sessionStatsKey{sessionID: "s1", domain: "embed.example", infoHash: harnessHash}),
		p.b.newStatsReader(statsKey("s1", strings.Repeat("a", 40))),
	}
	e := p.a.acquire(k, "5M", true)
	p.a.publish()
	p.b.fetch()
	// One snapshot of A: nothing to compare it with yet.
	if ev := p.rd.next(); ev.Conns != 0 || ev.Active || ev.Rate != "" {
		t.Errorf("first event %+v, want A not in it yet", ev)
	}
	e.bytes.Add(1000)
	e.wait.Add(int64(250 * time.Millisecond))
	ev := p.tick()
	if ev.BytesPerSec != 1000 || ev.Conns != 1 || !ev.Active || ev.Rate != "5M" || throttledOf(ev) != 0.25 {
		t.Errorf("event %+v throttled %v, want A's: 1000 B/s, conns 1, active, 5M, throttled 0.25", ev, throttledOf(ev))
	}
	p.a.release(e, true)
	if ev := p.tick(); !ev.Active || ev.Conns != 0 || ev.BytesPerSec != 500 {
		t.Errorf("event after A's request ended %+v, want active, conns 0, 500 B/s", ev)
	}
	if ev := p.tick(); ev.Active {
		t.Errorf("event after an idle second on A %+v, want inactive", ev)
	}
	for _, rd := range others {
		if ev := rd.next(); ev.BytesPerSec != 0 || ev.Conns != 0 || ev.Active || ev.Rate != "" {
			t.Errorf("stream on %+v reads %+v, want none of s1's traffic", rd.key, ev)
		}
		rd.close()
	}
}

// Traffic on both pods adds up; rate is B's own; throttled sums and clamps.
func TestSharedStatsTrafficOnBothPodsAddsUp(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	ea := p.a.acquire(k, "5M", true)
	eb := p.b.acquire(k, "50M", true)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	ea.bytes.Add(1000)
	ea.wait.Add(int64(250 * time.Millisecond))
	eb.bytes.Add(3000)
	eb.wait.Add(int64(500 * time.Millisecond))
	ev := p.tick()
	if ev.BytesPerSec != 4000 || ev.Conns != 2 || !ev.Active || ev.Rate != "50M" || throttledOf(ev) != 0.75 {
		t.Errorf("event %+v throttled %v, want 4000 B/s, conns 2, active, B's 50M, throttled 0.75", ev, throttledOf(ev))
	}
	// A at its cap alone, B half the time: 1.5, clamped.
	ea.wait.Add(int64(1750 * time.Millisecond))
	eb.wait.Add(int64(500 * time.Millisecond))
	if ev := p.tick(); throttledOf(ev) != 1 {
		t.Errorf("throttled %v, want 1", throttledOf(ev))
	}
}

// The merge rule, pinned without Redis.
func TestMergeStatsEvents(t *testing.T) {
	cases := []struct {
		name   string
		local  sessionStatsEvent
		others []sessionStatsEvent
		want   sessionStatsEvent
	}{
		{"no other pod: as it was",
			sessionStatsEvent{WindowSec: 5, BytesPerSec: 7, Conns: 1, Active: true, Rate: "5M", Throttled: ptr(0.5)}, nil,
			sessionStatsEvent{WindowSec: 5, BytesPerSec: 7, Conns: 1, Active: true, Rate: "5M", Throttled: ptr(0.5)}},
		{"bytes and conns add up",
			sessionStatsEvent{WindowSec: 5, BytesPerSec: 100, Conns: 1}, []sessionStatsEvent{{BytesPerSec: 50, Conns: 2}, {BytesPerSec: 25}},
			sessionStatsEvent{WindowSec: 5, BytesPerSec: 175, Conns: 3}},
		{"active on another pod",
			sessionStatsEvent{WindowSec: 5}, []sessionStatsEvent{{}, {Active: true}},
			sessionStatsEvent{WindowSec: 5, Active: true}},
		{"rate: this pod's first",
			sessionStatsEvent{WindowSec: 5, Rate: "50M"}, []sessionStatsEvent{{Rate: "5M"}},
			sessionStatsEvent{WindowSec: 5, Rate: "50M"}},
		{"rate: else the first other pod's that has one",
			sessionStatsEvent{WindowSec: 5}, []sessionStatsEvent{{}, {Rate: "5M"}, {Rate: "10M"}},
			sessionStatsEvent{WindowSec: 5, Rate: "5M"}},
		{"rate: an active pod's over this pod's idle one",
			sessionStatsEvent{WindowSec: 5, Rate: "50M"}, []sessionStatsEvent{{Rate: "10M"}, {Rate: "5M", Active: true}},
			sessionStatsEvent{WindowSec: 5, Rate: "5M", Active: true}},
		{"rate: this pod's while it is active",
			sessionStatsEvent{WindowSec: 5, Rate: "50M", Active: true}, []sessionStatsEvent{{Rate: "5M", Active: true}},
			sessionStatsEvent{WindowSec: 5, Rate: "50M", Active: true}},
		{"rate: the first active other pod's that has one",
			sessionStatsEvent{WindowSec: 5}, []sessionStatsEvent{{Active: true}, {Rate: "5M"}, {Rate: "10M", Active: true}, {Rate: "20M", Active: true}},
			sessionStatsEvent{WindowSec: 5, Rate: "10M", Active: true}},
		{"throttled absent everywhere: absent",
			sessionStatsEvent{WindowSec: 5}, []sessionStatsEvent{{}, {}},
			sessionStatsEvent{WindowSec: 5}},
		{"throttled on another pod only",
			sessionStatsEvent{WindowSec: 5}, []sessionStatsEvent{{Throttled: ptr(0.25)}},
			sessionStatsEvent{WindowSec: 5, Throttled: ptr(0.25)}},
		{"throttled 0 is an answer",
			sessionStatsEvent{WindowSec: 5}, []sessionStatsEvent{{Throttled: ptr(0)}},
			sessionStatsEvent{WindowSec: 5, Throttled: ptr(0)}},
		{"throttled adds up",
			sessionStatsEvent{WindowSec: 5, Throttled: ptr(0.25)}, []sessionStatsEvent{{Throttled: ptr(0.5)}},
			sessionStatsEvent{WindowSec: 5, Throttled: ptr(0.75)}},
		{"throttled clamps to 1",
			sessionStatsEvent{WindowSec: 5, Throttled: ptr(1)}, []sessionStatsEvent{{Throttled: ptr(0.5)}},
			sessionStatsEvent{WindowSec: 5, Throttled: ptr(1)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := mergeStatsEvents(c.local, c.others)
			gt, wt := throttledOf(got), throttledOf(c.want)
			got.Throttled, c.want.Throttled = nil, nil
			if got != c.want || gt != wt {
				t.Errorf("got %+v throttled %v, want %+v throttled %v", got, gt, c.want, wt)
			}
		})
	}
}

// B publishes its own entry too; its stream counts it once, from memory.
func TestSharedStatsOwnSnapshotCountsOnce(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	e := p.b.acquire(k, "5M", false)
	p.rd.next()
	for i := 0; i < 4; i++ {
		e.bytes.Add(1000)
		if ev := p.tick(); ev.BytesPerSec != 1000 || ev.Conns != 1 {
			t.Fatalf("tick %d: %+v, want B's own 1000 B/s and conns 1, once", i, ev)
		}
	}
	member, _ := p.mr.IsMember(sessionStatsPodsKey, "pod-b")
	if _, ok := published(t, p.mr, "pod-b")[sessionStatsDigest(k)]; !ok || !member {
		t.Errorf("B's own snapshot published %v, B in the set %v: want both", ok, member)
	}
}

// A pod that stops publishing (gone, or Redis gone under its publish only)
// reads as nothing after sessionStatsRemoteMisses reads, not before: a read
// can miss a publish. A miss repeats no news.
func TestSharedStatsStaleSnapshot(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	e := p.a.acquire(k, "", false)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	p.a.release(e, false)
	if ev := p.tick(); !ev.Active {
		t.Fatalf("event after A's request ended %+v, want active", ev)
	}
	e = p.a.acquire(k, "", false)
	if ev := p.tick(); ev.Conns != 1 {
		t.Fatalf("event %+v, want A's open request", ev)
	}
	p.a.release(e, false)
	if ev := p.tick(); !ev.Active || ev.Conns != 0 {
		t.Fatalf("event %+v, want the end read active", ev)
	}
	// A publishes no more. The end is old news.
	silent := func() sessionStatsEvent {
		p.cb.Advance(time.Second)
		p.b.fetch()
		return p.rd.next()
	}
	if ev := silent(); ev.Active {
		t.Errorf("first read A missed: %+v, want the end not read again", ev)
	}
	// Open on A when it went quiet: it says so until the misses run out.
	p.a.acquire(k, "", false)
	p.ca.Advance(time.Second)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	for i := 1; i < sessionStatsRemoteMisses; i++ {
		if ev := silent(); ev.Conns != 1 {
			t.Errorf("miss %d: %+v, want A's last conns still", i, ev)
		}
	}
	for i := 0; i < 3; i++ {
		if ev := silent(); ev.Conns != 0 || ev.Active {
			t.Errorf("after %d misses: %+v, want A read as nothing", sessionStatsRemoteMisses+i, ev)
		}
	}
	// A stream that opens now finds A's snapshot and never counts it.
	rd := p.b.newStatsReader(k)
	defer rd.close()
	for i := 0; i < 5; i++ {
		p.cb.Advance(time.Second)
		p.b.fetch()
		if ev := rd.next(); ev.Conns != 0 || ev.Active {
			t.Errorf("new stream, read %d: %+v, want A's left-behind snapshot never counted", i, ev)
		}
	}
}

// A pod quiet past the misses and back: its ring starts afresh, so its
// speed is over the time since it came back, never averaged over the quiet.
func TestSharedStatsPodBackAfterQuiet(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	e := p.a.acquire(k, "", false)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	p.tick()
	for i := 0; i < sessionStatsRemoteMisses+3; i++ {
		p.ca.Advance(time.Second)
		p.cb.Advance(time.Second)
		p.b.fetch()
		p.rd.next()
	}
	for i := 0; i < 3; i++ {
		e.bytes.Add(1000)
		ev := p.tick()
		// The first snapshot back starts the ring; from the second on A counts.
		if i == 0 && ev.BytesPerSec != 0 || i > 0 && (ev.BytesPerSec != 1000 || ev.Conns != 1) {
			t.Errorf("event %d after A came back %+v, want nothing yet, then 1000 B/s and conns 1", i, ev)
		}
	}
}

// A's entry stays published while idle, so B's stream keeps a baseline of
// it: the first request on A after a pause, over between two publishes, is
// seen. With live entries only published, A's field went stale 10 s after
// its last request, and this one was the first sample of a fresh ring.
func TestSharedStatsFirstRequestAfterQuietSeen(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	p.a.release(p.a.acquire(k, "", false), false)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	for i := 0; i < 20; i++ {
		p.tick()
	}
	e := p.a.acquire(k, "", false)
	e.bytes.Add(5000)
	p.a.release(e, false)
	if ev := p.tick(); !ev.Active || ev.BytesPerSec != 1000 {
		t.Errorf("event after a request on A that followed 20 s of quiet %+v, want active, 1000 B/s", ev)
	}
}

// A pod that is gone: its key expires sessionStatsSharedTTL after its last
// publish, and then it reads as nothing at once, misses or not, the stream
// forgets it and its id leaves the set.
func TestSharedStatsExpiredKey(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	p.a.acquire(k, "", false)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	if ev := p.tick(); ev.Conns != 1 {
		t.Fatalf("event %+v, want A's open request", ev)
	}
	if ttl := p.mr.TTL(sessionStatsPodKey("pod-a")); ttl != sessionStatsSharedTTL {
		t.Errorf("key TTL %v, want %v", ttl, sessionStatsSharedTTL)
	}
	p.mr.FastForward(sessionStatsSharedTTL)
	p.cb.Advance(time.Second)
	p.b.fetch()
	if ev := p.rd.next(); ev.Conns != 0 {
		t.Errorf("event after the key expired %+v, want nothing from A", ev)
	}
	if len(p.rd.sources) != 0 {
		t.Errorf("stream's sources %v after A's key expired, want A forgotten", p.rd.sources)
	}
	if member, _ := p.mr.IsMember(sessionStatsPodsKey, "pod-a"); member {
		t.Error("A still in the set after its key expired")
	}
}

// A live pod removed from the set by mistake (a reader saw its key gone just
// before it published again) is back on its next publish, and counts again
// from its second snapshot after that.
func TestSharedStatsPodRemovedByMistakeRejoins(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	e := p.a.acquire(k, "", false)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	if _, err := p.mr.SRem(sessionStatsPodsKey, "pod-a"); err != nil {
		t.Fatal(err)
	}
	p.cb.Advance(time.Second)
	p.b.fetch()
	p.rd.next()
	var ev sessionStatsEvent
	for i := 0; i < 2; i++ {
		e.bytes.Add(1000)
		ev = p.tick()
	}
	if member, _ := p.mr.IsMember(sessionStatsPodsKey, "pod-a"); !member {
		t.Error("A not back in the set after its next publish")
	}
	if ev.BytesPerSec != 1000 || ev.Conns != 1 {
		t.Errorf("second event after A was back %+v, want A's 1000 B/s and conns 1", ev)
	}
}

// A pod's key without a watched key's snapshot (its entry there is gone, its
// other entries keep the key): that pod's snapshot of the key reads as not
// advancing, as a hash field left behind did, so nothing past the misses,
// and an entry made there later counts from its second snapshot, its speed
// never averaged over the gap.
func TestSharedStatsEntryGoneFromPodReadsAsNothing(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	p.a.acquire(statsKey("s2", harnessHash), "", false)
	e := p.a.acquire(k, "", false)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	e.bytes.Add(1000)
	if ev := p.tick(); ev.BytesPerSec != 1000 {
		t.Fatalf("event %+v, want A's 1000 B/s", ev)
	}
	p.a.release(e, false)
	p.tick()
	p.a.idleTTL = -1
	p.a.sweep()
	if p.a.lookup(k) != nil || p.a.lookup(statsKey("s2", harnessHash)) == nil {
		t.Fatal("A's entry of s1 not dropped, or of s2 dropped")
	}
	for i := 0; i < 2*sessionStatsWindowSec; i++ {
		ev := p.tick()
		if i >= sessionStatsRemoteMisses-1 && (ev.BytesPerSec != 0 || ev.Conns != 0 || ev.Active) {
			t.Fatalf("event %d with s1 gone from A's key %+v: want nothing from A", i, ev)
		}
	}
	e = p.a.acquire(k, "", false)
	for i := 0; i < 3; i++ {
		e.bytes.Add(10000)
		ev := p.tick()
		if i == 0 && ev.BytesPerSec != 0 || i > 0 && ev.BytesPerSec != 10000 {
			t.Errorf("event %d after A's entry was made anew %+v, want nothing yet, then 10000 B/s", i, ev)
		}
	}
}

// A's entry is dropped, published missing once (A's key stays up with its
// other entry), and made anew with a request open: B's stream shows it at
// once, its bytes over the kept ring, as B's own ring reads a remade entry.
// Forgotten on the publish without it, A said nothing for a tick and then
// read its speed over a fresh ring of 1 s.
func TestSharedStatsEntryRemadeAfterAPublishWithoutIt(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	p.a.acquire(statsKey("s2", harnessHash), "", false)
	e := p.a.acquire(k, "", false)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	p.a.release(e, false)
	for i := 0; i < sessionStatsWindowSec+1; i++ {
		p.tick()
	}
	p.a.idleTTL = -1
	p.a.sweep()
	if p.a.lookup(k) != nil {
		t.Fatal("A's entry not dropped")
	}
	p.tick()
	e = p.a.acquire(k, "", false)
	// The kept ring spans 6 s: 5 s of the window and the tick missed.
	e.bytes.Add(6000)
	if ev := p.tick(); ev.BytesPerSec != 1000 || ev.Conns != 1 || !ev.Active {
		t.Errorf("event after A's entry was made anew %+v, want 1000 B/s, conns 1, active", ev)
	}
}

// A's entry is dropped and made anew between two publishes: its totals
// start over, under another id, and B reads them from zero, not as a fall.
func TestSharedStatsEntryRemadeOnOtherPod(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	e := p.a.acquire(k, "", false)
	e.bytes.Add(10 << 20)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	p.tick()
	p.a.release(e, false)
	p.a.idleTTL = -1
	p.a.sweep()
	if p.a.lookup(k) != nil {
		t.Fatal("A's entry not dropped")
	}
	e = p.a.acquire(k, "", false)
	e.bytes.Add(1000)
	// The ring's two earlier samples read as zeros: 1000 B over 2 s.
	if ev := p.tick(); ev.BytesPerSec != 500 || !ev.Active {
		t.Errorf("event after A's entry was made anew %+v, want 500 B/s, active", ev)
	}
}

// Redis down: the fetch fails, B's stream answers with B's own traffic on
// its next tick, and both pods count the failures. Back up, A is back in
// two ticks.
func TestSharedStatsRedisDown(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	ea := p.a.acquire(k, "", false)
	eb := p.b.acquire(k, "", false)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	add := func() { ea.bytes.Add(1000); eb.bytes.Add(3000) }
	add()
	if ev := p.tick(); ev.BytesPerSec != 4000 {
		t.Fatalf("event %+v, want 4000 B/s from both pods", ev)
	}
	readErrs := counterValue(t, promSessionStatsRedisCalls.WithLabelValues("read", "error"))
	publishErrs := counterValue(t, promSessionStatsRedisCalls.WithLabelValues("publish", "error"))
	p.mr.Close()
	add()
	if ev := p.tick(); ev.BytesPerSec != 3000 || ev.Conns != 1 {
		t.Errorf("event with Redis down %+v, want B's own 3000 B/s, conns 1", ev)
	}
	if counterValue(t, promSessionStatsRedisCalls.WithLabelValues("read", "error")) <= readErrs ||
		counterValue(t, promSessionStatsRedisCalls.WithLabelValues("publish", "error")) <= publishErrs {
		t.Error("failed read and publish not counted")
	}
	if err := p.mr.Restart(); err != nil {
		t.Fatal(err)
	}
	var ev sessionStatsEvent
	for i := 0; i < 2; i++ {
		add()
		ev = p.tick()
	}
	if ev.BytesPerSec != 4000 || ev.Conns != 2 {
		t.Errorf("second event after Redis came back %+v, want 4000 B/s, conns 2", ev)
	}
}

// B's reads fail for longer than the misses while A goes on publishing:
// each failed read is a miss of A, so A's ring starts afresh when reads come
// back, as after a hang or a quiet, and A's speed is never averaged over the
// outage. Kept, the ring read A's step to 10000 B/s as 1750, 2545, ...
func TestSharedStatsReadOutageRestartsRings(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	e := p.a.acquire(k, "", false)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	e.bytes.Add(1000)
	if ev := p.tick(); ev.BytesPerSec != 1000 {
		t.Fatalf("event %+v, want A's 1000 B/s", ev)
	}
	down := miniredis.RunT(t)
	down.SetError("LOADING down")
	dead := redis.NewClient(&redis.Options{Addr: down.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = dead.Close() })
	good := p.b.shared.rc
	p.b.shared.rc = dead
	for i := 0; i < 2*sessionStatsWindowSec; i++ {
		e.bytes.Add(1000)
		if ev := p.tick(); ev.BytesPerSec != 0 || ev.Conns != 0 {
			t.Fatalf("event %d with B's reads failing %+v, want B's own: nothing", i, ev)
		}
	}
	p.b.shared.rc = good
	for i := 0; i < 3; i++ {
		e.bytes.Add(10000)
		ev := p.tick()
		if i == 0 && ev.BytesPerSec != 0 || i > 0 && ev.BytesPerSec != 10000 {
			t.Errorf("event %d after reads came back %+v, want nothing yet, then A's 10000 B/s", i, ev)
		}
	}
}

// One failed read is a miss of A, not A gone: A is in the very first event
// after reads come back. Read as gone, A's ring restarted and it was out of
// that event too.
func TestSharedStatsOneFailedReadKeepsOtherPod(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	e := p.a.acquire(k, "", false)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	e.bytes.Add(1000)
	if ev := p.tick(); ev.BytesPerSec != 1000 {
		t.Fatalf("event %+v, want A's 1000 B/s", ev)
	}
	down := miniredis.RunT(t)
	down.SetError("LOADING down")
	dead := redis.NewClient(&redis.Options{Addr: down.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = dead.Close() })
	good := p.b.shared.rc
	p.b.shared.rc = dead
	e.bytes.Add(1000)
	p.tick()
	p.b.shared.rc = good
	e.bytes.Add(1000)
	if ev := p.tick(); ev.BytesPerSec == 0 || ev.Conns != 1 {
		t.Errorf("first event after one failed read %+v, want A still in it", ev)
	}
}

// Three pods, B reading: C dies (its key expires), A lives. B's stream keeps
// A's traffic under A's id and forgets C; C leaves the set, A stays in it.
func TestSharedStatsThreePodsOneGone(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	c, cc := sharedPod(t, p.mr.Addr(), "pod-0") // first in the set's order
	ea := p.a.acquire(k, "", false)
	ec := c.acquire(k, "", false)
	c.publish()
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	step := func(withC bool) sessionStatsEvent {
		ea.bytes.Add(1000)
		if withC {
			ec.bytes.Add(3000)
			cc.Advance(time.Second)
			c.publish()
		}
		return p.tick()
	}
	if ev := step(true); ev.BytesPerSec != 4000 || ev.Conns != 2 {
		t.Fatalf("event %+v, want A's and C's 4000 B/s, conns 2", ev)
	}
	p.mr.FastForward(sessionStatsSharedTTL)
	if ev := step(false); ev.BytesPerSec != 1000 || ev.Conns != 1 {
		t.Errorf("event after C's key expired %+v, want A's 1000 B/s alone", ev)
	}
	if _, ok := p.rd.sources["pod-0"]; ok {
		t.Error("C still a source after its key expired")
	}
	if m, _ := p.mr.IsMember(sessionStatsPodsKey, "pod-0"); m {
		t.Error("C still in the set after its key expired")
	}
	if m, _ := p.mr.IsMember(sessionStatsPodsKey, "pod-a"); !m {
		t.Error("A removed from the set")
	}
}

// slowReplies is a Redis whose every reply comes d late.
type slowReplies time.Duration

func (slowReplies) DialHook(next redis.DialHook) redis.DialHook { return next }

func (d slowReplies) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		time.Sleep(time.Duration(d))
		return err
	}
}

func (d slowReplies) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		err := next(ctx, cmds)
		time.Sleep(time.Duration(d))
		return err
	}
}

// Replies slower than sessionStatsRedisTimeout, with thp's client options
// (the deadline does not bound a reply): the fetch's two calls each have a
// deadline of their own, so B still reads A. Sharing one, the MGET failed at
// once on the deadline SMEMBERS spent, and every read failed.
func TestSharedStatsSlowRepliesStillRead(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	e := p.a.acquire(k, "", false)
	p.a.publish()
	p.b.fetch() // dials B's connection, with its HELLO, before Redis slows
	p.rd.next()
	p.b.shared.rc.AddHook(slowReplies(sessionStatsRedisTimeout + 50*time.Millisecond))
	e.bytes.Add(1000)
	if ev := p.tick(); ev.BytesPerSec != 1000 || ev.Conns != 1 {
		t.Errorf("event with slow replies %+v, want A's 1000 B/s, conns 1", ev)
	}
}

// blackhole is a Redis that accepts connections and never answers; accepted
// counts them.
func blackhole(t *testing.T) (addr string, accepted func() int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return ln.Addr().String(), func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(conns)
	}
}

// Redis that hangs, with thp's client options (ContextTimeoutEnabled off, a
// long ReadTimeout): the fetch hangs, the stream's ticks do not, and once
// the last good fetch is sessionStatsRemoteMisses ticks old they answer
// with B's own traffic.
func TestSharedStatsRedisHangs(t *testing.T) {
	k := statsKey("s1", harnessHash)
	p := newTwoPods(t, k)
	ea := p.a.acquire(k, "", false)
	eb := p.b.acquire(k, "", false)
	p.a.publish()
	p.b.fetch()
	p.rd.next()
	ea.bytes.Add(1000)
	eb.bytes.Add(3000)
	if ev := p.tick(); ev.BytesPerSec != 4000 {
		t.Fatalf("event %+v, want 4000 B/s from both pods", ev)
	}
	addr, accepted := blackhole(t)
	hung := redis.NewClient(&redis.Options{Addr: addr, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second})
	t.Cleanup(func() { _ = hung.Close() })
	p.b.shared.rc = hung
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.b.fetch()
	}()
	t.Cleanup(func() { _ = hung.Close(); <-done })
	eventually(t, "the fetch to reach Redis", func() bool { return accepted() > 0 })
	// Past its context's deadline, still waiting: the deadline does not
	// bound a reply with these options.
	time.Sleep(sessionStatsRedisTimeout + 200*time.Millisecond)
	var ev sessionStatsEvent
	for i := 0; i < sessionStatsRemoteMisses; i++ {
		p.cb.Advance(time.Second)
		eb.bytes.Add(3000)
		start := time.Now()
		ev = p.rd.next()
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Errorf("tick %d took %v with Redis hung", i, d)
		}
	}
	select {
	case <-done:
		t.Fatal("the fetch returned: Redis did not hang")
	default:
	}
	if ev.BytesPerSec != 3000 || ev.Conns != 1 {
		t.Errorf("event %d ticks into the hang %+v, want B's own 3000 B/s, conns 1", sessionStatsRemoteMisses, ev)
	}
}

// Every entry is published, an idle one too, so that a stream keeps a
// baseline of it (TestSharedStatsFirstRequestAfterQuietSeen). At most
// maxPublish, the rest counted.
func TestSharedStatsPublishes(t *testing.T) {
	mr := miniredis.RunT(t)
	s, clk := sharedPod(t, mr.Addr(), "pod-a")
	open, idle := statsKey("open", harnessHash), statsKey("idle", harnessHash)
	s.release(s.acquire(idle, "", false), false)
	clk.Advance(sessionStatsIdleTTL)
	s.acquire(open, "", false)
	s.publish()
	snaps := published(t, mr, "pod-a")
	for _, k := range []sessionStatsKey{open, idle} {
		if _, ok := snaps[sessionStatsDigest(k)]; !ok {
			t.Errorf("%s not published", k.sessionID)
		}
	}
	s.shared.maxPublish = 1
	left := counterValue(t, promSessionStatsUnpublished)
	s.publish()
	if n := len(published(t, mr, "pod-a")); n != 1 {
		t.Errorf("%d entries published at a cap of 1, want 1", n)
	}
	if got := counterValue(t, promSessionStatsUnpublished) - left; got != 1 {
		t.Errorf("unpublished grew by %v, want 1", got)
	}
}

// publish holds s.mu, which every counted response takes in open, over at
// most maxPublish entries: a map at its cap is not copied once a second.
func TestSharedStatsPublishCopiesAtMostTheCap(t *testing.T) {
	mr := miniredis.RunT(t)
	s, _ := sharedPod(t, mr.Addr(), "pod-a")
	const entries = 20000
	for i := 0; i < entries; i++ {
		s.acquire(statsKey(strconv.Itoa(i), harnessHash), "", false)
	}
	s.shared.maxPublish = 10
	alloc := uint64(math.MaxUint64)
	var before, after runtime.MemStats
	for i := 0; i < 3; i++ {
		runtime.ReadMemStats(&before)
		s.publish()
		runtime.ReadMemStats(&after)
		alloc = min(alloc, after.TotalAlloc-before.TotalAlloc)
	}
	// A copy of the map is ~56 B an entry: ~1.1 MB here.
	if alloc > 256<<10 {
		t.Errorf("publish of %d of %d entries allocated %d B, want the cap's worth, not the map's", s.shared.maxPublish, entries, alloc)
	}
}

// The digest is of the three parts, none spelling another's: the sessionID
// and the domain are the token's and may hold anything.
func TestSessionStatsDigest(t *testing.T) {
	keys := []sessionStatsKey{
		{sessionID: "a:b", domain: "c", infoHash: harnessHash},
		{sessionID: "a", domain: "b:c", infoHash: harnessHash},
		{sessionID: "a", domain: "bc", infoHash: harnessHash},
		{sessionID: "ab", domain: "c", infoHash: harnessHash},
		{sessionID: `a"`, domain: `"c`, infoHash: harnessHash},
		{sessionID: `a`, domain: `""c`, infoHash: harnessHash},
	}
	seen := map[string]sessionStatsKey{}
	for _, k := range keys {
		d := sessionStatsDigest(k)
		if o, ok := seen[d]; ok {
			t.Errorf("%+v and %+v share %s", k, o, d)
		}
		seen[d] = k
	}
	if d := sessionStatsDigest(statsKey("viewer-session", harnessHash)); strings.Contains(d, "viewer-session") {
		t.Errorf("digest %q, want no session in clear", d)
	}
}

// Every key has one hash tag, so that the MGET of all the pods' keys names
// one slot under Redis Cluster, which refuses it CROSSSLOT otherwise. miniredis
// checks neither (its CLUSTER KEYSLOT answers 163 for any key), so the tag is
// read here by Redis Cluster's rule: what is between the first '{' and the
// next '}', when not empty, else the whole key.
func TestSessionStatsKeysShareHashTag(t *testing.T) {
	hashed := func(key string) string {
		if i := strings.IndexByte(key, '{'); i >= 0 {
			if j := strings.IndexByte(key[i+1:], '}'); j > 0 {
				return key[i+1 : i+1+j]
			}
		}
		return key
	}
	want := hashed(sessionStatsPodsKey)
	for _, pod := range []string{"pod-a", "TNXVYJ5WV4OKMKBRFHKXZ3NFRM"} {
		if got := hashed(sessionStatsPodKey(pod)); got != want {
			t.Errorf("pod %s's key hashes %q, the set %q: want one slot", pod, got, want)
		}
	}
}

// A stream on B over HTTP reports A's download: the handler reads through
// the shared reader and lets go of its key when it ends.
func TestSessionStatsStreamReportsOtherPods(t *testing.T) {
	mr := miniredis.RunT(t)
	a, ca := sharedPod(t, mr.Addr(), "pod-a")
	b, cb := sharedPod(t, mr.Addr(), "pod-b")
	web := &Web{
		claims:  &Claims{apiKey: "k", apiSecret: statsSecret},
		stats:   b,
		closing: make(chan struct{}),
		gs:      cs.NewGracefulServer(time.Second),
	}
	srv := newStatsServer(t, web)
	k := statsKey("s1", harnessHash)
	e := a.acquire(k, "5M", false)
	s := openStats(t, statsURL(srv.URL, harnessHash, statsToken(t, statsSecret, "s1")))
	s.next(t)
	sync := func() map[string]any {
		ca.Advance(time.Second)
		a.publish()
		b.fetch()
		cb.Advance(time.Second)
		return s.next(t)
	}
	sync()
	e.bytes.Add(2000)
	ev := sync()
	if field(t, ev, "bytes_per_sec") != 2000 || field(t, ev, "conns") != 1 || !boolField(t, ev, "active") || ev["rate"] != "5M" {
		t.Errorf("event %v, want A's download", ev)
	}
	s.cancel()
	eventually(t, "the stream to let go of its key", func() bool {
		b.shared.mu.Lock()
		defer b.shared.mu.Unlock()
		return len(b.shared.watched) == 0
	})
}

// NewWeb shares session stats through the limiter's Redis client: an entry
// counted on it is in Redis within a second or two, in its own key.
// Without a client (no bucket pool) nothing is shared.
func TestNewWebSharesSessionStats(t *testing.T) {
	set := flag.NewFlagSet("thp-test", flag.ContinueOnError)
	for _, f := range RegisterWebFlags(nil) {
		f.Apply(set)
	}
	c := cli.NewContext(cli.NewApp(), set, nil)
	if web := NewWeb(c, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil); web.stats.shared != nil {
		web.Close()
		t.Fatal("stats shared without a Redis client")
	} else {
		web.Close()
	}
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })
	web := NewWeb(c, nil, nil, nil, nil, NewHybridBucketPool(rc), nil, nil, nil, nil, nil)
	t.Cleanup(web.Close)
	if web.stats.shared == nil {
		t.Fatal("stats not shared with a Redis client")
	}
	k := statsKey("s1", harnessHash)
	web.stats.acquire(k, "5M", false)
	eventually(t, "the entry to be published", func() bool {
		member, _ := mr.IsMember(sessionStatsPodsKey, web.stats.shared.self)
		_, ok := published(t, mr, web.stats.shared.self)[sessionStatsDigest(k)]
		return member && ok
	})
	// And it reads the keys its streams watch: another pod's snapshot
	// reaches a stream's next tick.
	a, _ := sharedPod(t, mr.Addr(), "pod-a")
	ka := statsKey("s2", harnessHash)
	a.acquire(ka, "5M", false)
	a.publish()
	rd := web.stats.newStatsReader(ka)
	defer rd.close()
	eventually(t, "another pod's snapshot to be read", func() bool {
		sh := web.stats.shared
		sh.mu.Lock()
		defer sh.mu.Unlock()
		_, ok := sh.fetched["pod-a"][sessionStatsDigest(ka)]
		return ok
	})
}

// The owner's requirement (2026-12-18): Redis commands do not grow with the
// entries and the streams. A pod's tick is SET and SADD, and SMEMBERS and
// MGET while a stream is open on it, with one entry and with 1000, every
// one of them watched. A hash per key would have taken 2 commands an entry
// and 1 a watched key: ~2000 a second on Dragonfly, as much again as the
// limiter. B keeps only the watched keys of A's snapshots.
func TestSharedStatsCommandsPerTick(t *testing.T) {
	count := func(entries int) int {
		mr := miniredis.RunT(t)
		a, _ := sharedPod(t, mr.Addr(), "pod-a")
		b, _ := sharedPod(t, mr.Addr(), "pod-b")
		a.acquire(statsKey("unwatched", harnessHash), "5M", false)
		for i := 0; i < entries; i++ {
			k := statsKey(strconv.Itoa(i), harnessHash)
			a.acquire(k, "5M", false)
			b.acquire(k, "5M", false)
			t.Cleanup(b.newStatsReader(k).close)
		}
		tick := func() {
			a.publish()
			b.publish()
			b.fetch()
		}
		tick() // dials, and the client's HELLO
		before := mr.CommandCount()
		tick()
		n := mr.CommandCount() - before
		b.shared.mu.Lock()
		defer b.shared.mu.Unlock()
		if n := len(b.shared.fetched["pod-a"]); n != entries {
			t.Fatalf("B kept %d of A's snapshots, want the %d it watches", n, entries)
		}
		return n
	}
	one, many := count(1), count(1000)
	if one != 6 || many != one {
		t.Errorf("a tick of two pods, one reading: %d commands with 1 entry, %d with 1000; want 6 each", one, many)
	}
}

// A snapshot's size in a pod's key, for the cost in the docs, on synthetic
// entries: an idle one of an unlimited viewer, no rate (113 B), one of a
// limited viewer at typical magnitudes (147 B), and a heavy one's past
// today's (157 B: a pod up 30 days, 10 million entries made, 100 GiB and
// 1000 s of limiter wait).
func TestSharedStatsSnapshotSize(t *testing.T) {
	cases := []struct {
		name              string
		rate              string // "": unlimited, and the entry left idle
		up, open          time.Duration
		made              uint64
		bytes, wait, ends int64
		maxPerSnapshot    float64
	}{
		{"idle", "", 3 * 24 * time.Hour, 10 * time.Minute, 200_000, 50 << 20, 0, 5, 120},
		{"typical", "50M", 3 * 24 * time.Hour, 10 * time.Minute, 200_000, 2 << 30, int64(60 * time.Second), 30, 150},
		{"heavy", "50M", 30 * 24 * time.Hour, time.Hour, 10_000_000, 100 << 30, int64(1000 * time.Second), 1000, 165},
	}
	for _, c := range cases {
		mr := miniredis.RunT(t)
		s, clk := sharedPod(t, mr.Addr(), "pod-a")
		clk.Advance(c.up)
		s.made = c.made
		const n = 270
		for i := 0; i < n; i++ {
			e := s.acquire(statsKey(strconv.Itoa(i), harnessHash), c.rate, c.rate != "")
			e.bytes.Add(c.bytes)
			e.wait.Add(c.wait)
			e.ends.Add(c.ends)
			if c.rate == "" {
				s.release(e, false)
			}
		}
		clk.Advance(c.open)
		s.publish()
		b, err := mr.Get(sessionStatsPodKey("pod-a"))
		if err != nil {
			t.Fatal(err)
		}
		per := float64(len(b)) / n
		t.Logf("%s: %d entries, %d B, %.0f B a snapshot", c.name, n, len(b), per)
		if per > c.maxPerSnapshot {
			t.Errorf("%s: %.0f B a snapshot, the docs say at most %v", c.name, per, c.maxPerSnapshot)
		}
	}
}

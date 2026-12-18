# torrent-http-proxy

Special HTTP-proxy that has several features:

1. Routes requests to internal kubernetes resources (services/jobs).
2. Deploys kubernetes job on demand.

   For example if path `/08ada5a7a6183aae1e09d831df6748d566095a10/Sintel%2FSintel.mp4` was called
   then a new [torrent-web-seeder](https://github.com/webtor-io/torrent-web-seeder) job will be started with injected environment
   variable `INFO_HASH=08ada5a7a6183aae1e09d831df6748d566095a10`. Proxy will wait until pod will be ready and then proxy requst to
   it with path `/Sintel%2FSintel.mp4`. All following requests will be proxied to this pod.

3. Grants HTTP-access to GRPC-services (including jobs)
4. Provides Token-authentication
5. Performs chaining of service calls (matryoshka-style)

   For example `/08ada5a7a6183aae1e09d831df6748d566095a10/Sintel%2FSintel.mp4~hls/index.m3u8` will be processed with following steps:
   
   1. Proxy deploys [content-transcoder](https://github.com/webtor-io/content-transcoder) job with injected environment variable `SOURCE_URL=%PROXY_URL%/08ada5a7a6183aae1e09d831df6748d566095a10/Sintel%2FSintel.mp4`. `~hls` is the keyword that indicates what
   job or service should be invoked.
   2. [content-transcoder](https://github.com/webtor-io/content-transcoder) requests `SOURCE_URL` for transcoding.
   3. Proxy deploys [torrent-web-seeder](https://github.com/webtor-io/torrent-web-seeder) job with injected environment variable `INFO_HASH=08ada5a7a6183aae1e09d831df6748d566095a10`.
   4. Proxy serves `/index.m3u8` from [content-transcoder](https://github.com/webtor-io/content-transcoder)

   There might be more services in chain. There is no limitation.

## Server usage

```
% ./torrent-http-proxy help
NAME:
   torrent-http-proxy - Proxies all the things

USAGE:
   torrent-http-proxy [global options] command [command options] [arguments...]

VERSION:
   0.0.1

COMMANDS:
   help, h  Shows a list of commands or help for one command

GLOBAL OPTIONS:
   --host value                     listening host
   --port value                     http listening port (default: 8080)
   --jwt-secret value               JWT Secret [$SECRET]
   --redis-host value               redis host (default: "localhost") [$REDIS_MASTER_SERVICE_HOST, $ REDIS_SERVICE_HOST]
   --redis-port value               redis port (default: 6379) [$REDIS_MASTER_SERVICE_PORT, $ REDIS_SERVICE_PORT]
   --job-node-affinity-key value    Node Affinity Key [$JOB_NODE_AFFINITY_KEY]
   --job-node-affinity-value value  Node Affinity Key [$JOB_NODE_AFFINITY_VALUE]
   --job-namespace value            Job namespace (default: "webtor") [$JOB_NAMESPACE]
   --probe-host value               probe listening host
   --probe-port value               probe listening port (default: 8081)
   --help, -h                       show help
   --version, -v                    print the version
```

## Routing by infohash

Services with `distribution: NodeHash` are resolved in two rendezvous
steps (`services/rendezvous.go`: rank candidates by sha1(infohash,
candidate), highest wins). First the node, over node names — rest-api
ranks nodes with an identical copy of the function to send the client to
the node this proxy will call home, and lists the runners-up as fallbacks;
both repositories pin the same literal test vector. Then the pod within
that node, over pod IPs. A node or pod that leaves moves only the hashes
it owned; one that joins takes an even share from each. A stream cut
mid-transfer is resumed on the same pod first, while it is a ready
endpoint; a retry that then excludes the failed pod lands on the same
runner-up from every proxy instance. A GET or HEAD without a body that a
pod did not answer at all (refused, or reset or closed before the first
byte of a response, as a pod being replaced does at the end of its drain)
goes once more to the pod the hash resolves to without it: at once, or,
with no other pod, after `--retry-delay` and a second pick. From a seeder
only when the attempt failed within 60 s of being sent: its stall guard
closes a request the same way after 10 min without data, and another pod
would only wait as long again. A pod that
refuses the connection is left out of every request through that thp instance for 30 s (each instance keeps its own list).
`distribution: Hash` is the pod step
alone. An endpoint address with no node (not backed by a pod) takes no part
in the node step; when no address names a node, NodeHash is the pod step
alone over all of them.

## Shutdown

On SIGTERM the proxy stops accepting connections and lets the requests in
flight (downloads, segments) finish for up to `--shutdown-timeout` /
`WEB_SHUTDOWN_TIMEOUT` (default 20s; the chart sets 60s), then cuts what is
still open; a client resumes with Range. Streams that never end on their own
end first: session-stats streams and the seeder's `?stats` streams (web-ui's
status page, which reopens them on the new pod). `?warmup` streams are
drained like downloads: their end means "warmup complete". ClickHouse, Redis
and the probe close only after the drain, so a finishing request still gets
its analytics row. Keep `terminationGracePeriodSeconds` at least preStop
sleep + timeout + 2s.

A download longer than the timeout still holds the drain to its end: on a
busy pod the drain runs the whole timeout and logs the Warn `web shutdown
timed out, closing remaining connections`. That is expected on a rollout; it
means downloads were cut, not that the drain is stuck.

The first rollout of this version does not drain: each old pod terminates
under its own spec (no preStop, the old grace period) and runs the old
binary, which exits on SIGTERM. `maxSurge: 1` does apply, so every node gets
a Ready replacement first. Judge the drain on the second rollout
(`kubectl -n webtor rollout restart ds/torrent-http-proxy`): `closing web`
and `web closed` in the old pod's log about 10 s after its deletion, and
ingress 502s and the TTFB count against the first rollout and against the
same hour a day before.

The web port is bound before the probe starts listening, so the pod cannot
answer Ready while its web port is unbound; a port that cannot be bound ends
the process before any probe is served.

## Bandwidth limit

With `--use-bandwidth-limit`, an external request (see Internal callers) whose token carries
`rate` (bits per second in bytefmt units: `5M`, `50M`) and `sessionID` is
paced by a token bucket holding one second of that rate. There is one bucket
per session and rate: the session's requests at one rate share it on every
proxy instance, through Redis; its requests at another rate (grace segments
at `50M` next to the tier's `5M`) draw on a bucket of their own. `5M` and
`5MB` are one rate. The Redis key is `bw:limit:<sessionID>:<rate in bytes per
second>` (`5M` → `bw:limit:<sessionID>:655360`) and expires 5 minutes after
its last use. Without Redis configured, or while it is unreachable, each
instance limits on its own. A token without `sessionID` or without `rate` is
not limited; a `rate` that does not parse (`5X`, empty, a bare number) fails
every request on the token with 500. A `sessionID` of `""` (web-ui's token
for a viewer it has no session for yet) is limited by its `remoteAddress`
claim in its place: `bw:limit:<remoteAddress>:<rate in bytes per second>`.
Without that claim too (a grace token of such a viewer) all such tokens at
one rate share one bucket, `bw:limit::<rate in bytes per second>`.

## Internal callers

Limits and per-viewer accounting apply to external requests only: the
session limiter, the session IP check, the bandwidth limit and session
stats. A request is internal when the connection comes from a pod of one of
the services the proxy routes to (the addresses in their Kubernetes
Endpoints, ready or not, refreshed every second from the endpoints cache
routing uses and kept for two minutes after they leave), or from an address
listed in `INTERNAL_CALLER_ADDRS` (`--internal-caller-addrs`, comma-separated
IPs). Those are services fetching on a viewer's behalf (nginx-vod reading the
mp4 behind a segment, the transcoder or the prober reading the source, the
archiver reading each file) while serving the viewer's own request, which was
limited already. Headers play no part: X-Forwarded-For is the client's to
write, and nginx-vod passes the viewer's on. Everything else, the ingress
included, is external. Services located through the environment
(`endpointsProvider: Environment`) name a destination, not a caller, and add
nothing: with every service on one host, list the address the services
connect from in `INTERNAL_CALLER_ADDRS` and have the front proxy connect from
a different one, or the front's traffic is internal too.

The closing log line carries `source` (`internal`/`external`, this
classification) and, on internal requests, `caller` (the service). Routing is
independent of it: a request without X-Forwarded-For is not steered to the
proxy's own node, as before.

## Refusals

The proxy's own refusals (an expired or invalid token, a private torrent, the
session limiter's 429, a file that is not there, a broken link, its own
failures) are a bare status with no body, so download managers, apps and
players get nothing they could write into a file; the limiter's 429 carries
`Retry-After: 5`. The exception is the private torrent gate, which answers
`text/plain` `private_torrent: <outcome>` (a failed lookup: a bare 403, 404
or 503). Only a browser's top-level navigation (`Sec-Fetch-Dest:
document`) gets the same status with a short English page saying what
happened and what to do, for example "Too many files from this torrent at
once: up to 5 large files from one torrent can download at the same time".
The page holds nothing from the request and no brand wording. Responses of
the services behind the proxy pass through unchanged.

## Session stats

Contract for web-ui:

```
GET <scheme>://<node host>/session-stats/<infohash>?token=<JWT minted by web-ui: sessionID, domain, hash=<infohash>, the viewer's usual claims and exp, no iat/nbf>&api-key=<key>
host = the host of a thp export URL for this resource fetched with use-premium-domain=false (premium edge buffers SSE); with Redis any node's host reports the session's traffic on every node.
200 text/event-stream, X-Accel-Buffering: no, no CORS. Event every 1 s: {"window_sec":5,"bytes_per_sec":…, "conns":…, "active":true|false, "rate":"5M"?, "throttled":0..1?} — active = a content request of this session for this infohash was open at some moment since this stream's previous event (open now, or ended since, however short; the first event: open now); a request counts, in active as in conns, from its final response headers: one still waiting upstream for its first byte (a transcoder segment not produced yet) is in neither, however long it waits; judge presence by active, not conns: conns is read once a second and misses segment fetches shorter than that. Proxies before active send no such field: fall back to conns > 0 or bytes_per_sec > 0 (the latter stays up to window_sec after the last byte). throttled = the limiter wait of this session's requests for this infohash, grace segments excepted, summed, over the window's wall time, clamped to 1 (one request: the share of time the limiter held it; N parallel requests held together read 1 at 1/N of the time, so judge the plan by throttled with bytes_per_sec near rate); omitted when no limited request was open in the window. First event has a zero-length window: treat its speed as unknown; until the stream is window_sec old, bytes_per_sec and throttled cover only its age.
The stream ends at the token's exp and on thp shutdown: mint a new token for every open and reopen. 403 wrong or expired token, 429 over 4 streams per (session, domain, infohash) or 32 per session, 503 over 5000 per pod.
```

The proxy serves this itself. It streams Server-Sent Events, one per second
(the first one right away), about what the proxy delivers to the token's
session for that torrent: on every instance when Redis is configured, on
this one when it is not (see "Every instance" below):

```
data: {"window_sec":5,"bytes_per_sec":655360,"conns":1,"active":true,"rate":"5M","throttled":0.93}
```

- `bytes_per_sec`: bytes delivered to the session for the torrent over the
  last `window_sec` seconds (over the stream's age while it is younger)
- `conns`: content requests open now, read once a second. A segment
  fetched in less than that between two readings is not in it
- `active`: a content request was open at some moment since this stream's
  previous event: one is open now, or one ended since, however short. The
  first event has no previous one and says whether one is open now. A
  request is open, here and in `conns`, from its final response headers on:
  one still waiting upstream for its first byte (content-transcoder holds a
  segment request until the segment is produced) is in neither, however
  long it waits. Always present, `false` included; a proxy without it sends
  no such field. Tabs of one viewer each get their own answer
- `rate`: the rate claim of the latest content request not on a grace
  token (the viewer's own rate); absent when none. With Redis, the latest
  as near as the instances can tell (see "Every instance")
- `throttled`: the limiter wait of all the session's requests for the
  torrent but grace segments, summed, over the same span of wall time (the
  stream's age while it is younger), clamped to 1. For one request it is
  the share of the time the limiter held it. It is not the share of time
  any request was held: the session's requests at one rate share one
  bucket, a dry bucket holds them all at once and each one's wait counts,
  so N parallel requests held together for 1/N of the window already read
  1. With `bytes_per_sec` near the rate that is the tier binding; well
  below it, the sum overstates. Absent when no bandwidth-limited request
  was open in the window, which is not the same as 0

The first event covers no time yet: `bytes_per_sec` is 0 and `throttled`
is absent even while a download runs. Treat the speed as unknown until the
second event. Events two to five cover the 1 to 4 seconds the stream has
been open, not `window_sec`, so they swing with where a segment fetch falls.

Content counts when it is a 2xx, non-event-stream response to a request
with the same `sessionID` and `domain` claims for that torrent, other than
a cache probe (a `done` key in the query: rest-api asks it on the viewer's
token, and the seeder answers with a status, no content). A token
without `sessionID` (such as today's grace segment token) counts nowhere. A
grace segment token (`kind` grace) with them counts in `bytes_per_sec`,
`conns` and `active`, not in `rate` or `throttled`: its 50M is the grace
window's, not the viewer's, so inside grace `bytes_per_sec` can exceed the
`rate` with `throttled` near 0, and grace bytes stay in the window for up
to `window_sec` after it ends.

The token is HS256 with the API secret, the one web-ui signs grace tokens
with: the viewer's ordinary claims plus the standard `hash` claim = the
infohash (any case), a non-empty `sessionID` and a numeric `exp` later than
the current second; `domain` keys the stream like content (absent reads as
`default`). Leave `iat` and `nbf` out: they are checked with no leeway, so a
web-ui clock a second ahead of the proxy's makes a fresh token a 403. The
token is checked when the stream opens and the stream ends at its `exp`, so
mint a new one for every open and reopen. Export tokens, which browsers see,
carry no `hash` and never open the stream. The stream's token is an ordinary
token bound to one torrent: on content it serves that torrent at the viewer's
rate, like the export token, so mint it with the viewer's `rate`.

Status codes: 400 for an infohash that is not 40 hex digits (checked first),
403 for anything wrong with the token or api-key (a missing `sessionID`
included), 429 over 4 streams per (session, domain, infohash) or 32 per
session, 503 over 5000 streams. The per-torrent cap is what one token can
take, so a leaked token cannot lock its session out of other torrents. No
answer carries CORS headers: the reader is web-ui's backend. Call it on a
host with no buffering proxy in front: the events are ~120 bytes a second
and a buffering proxy holds them back.

### Every instance

Each instance counts what it delivers in memory. With Redis configured (the
limiter's, `--redis-host`), once a second it also writes a snapshot of its
counts for every (session, domain, infohash) it holds, idle ones included
(a key is held 60 s after its last request), all in one Redis string of its
own, `session-stats:{p}:<instance id>` (a random id; a JSON object by the
sha1 of the three, no session in clear), which expires 5 s after its last
write, and adds its id to the set `session-stats:{p}`: one pipeline, `SET`
and `SADD`. While it has a stream open it then reads the set (`SMEMBERS`)
and the other instances' strings in one `MGET`, and keeps the snapshots of
the keys its streams watch; an id whose string has expired (the instance is
gone) is removed from the set (`SREM`), and an instance removed by mistake
adds itself back on its next write. `{p}` is a hash tag: both names are in
one slot, so the `MGET` is valid under Redis Cluster too. Each stream adds
the other instances' events to its own: `bytes_per_sec` and `conns` add up,
`active` is any instance's, and `throttled` is the sum of the instances
that have one, clamped to 1 (each is its wait over the same window, and the
instances share the session's bucket), absent when none has. `rate` is this
instance's while it has a request active, else that of the first other
instance with one active, else this instance's, else another's: a key keeps
the rate of its last request the 60 s it is held, and after a change of
plan an idle instance must not outvote the one serving the viewer. Another
instance's traffic shows a second or two later than this one's, and from
its second snapshot on. An instance whose snapshot stops changing for 3 s
(it is gone) drops out, and so does every instance after 3 failed reads in
a row. An instance whose string lacks the key (it dropped the key) reads as
a snapshot that stopped changing; one whose string expired drops out at
once. Each counts again from its second snapshot after that, so its speed
is never averaged over the gap. While Redis fails,
streams report their own instance only. A Redis that hangs is noticed by
the 3 s rule alone: the client waits up to its 30 s read timeout for a
reply, and only then is the call counted as an error and logged, so for
that long streams report their own instance with no metric saying so. A
Redis slow enough to stretch the 1 s write-and-read cycle past about 3 s
reads like one that hangs: own instance only, possibly flickering between
that and every instance. The first request of a key on another instance
(its first there, or the first after 60 s of quiet), over before that
instance's next snapshot, is not seen.

Why: since rest-api#27 (vault-spread, 2026-12-18) the downloads of a
torrent Vault holds whole go to a node picked per session while its stream
stays on the torrent's home node, and web-ui opens one stream on one of the
two hosts. Before, per instance was enough: every export URL of an infohash
pointed at its home node. Without Redis an instance still reports only its
own traffic, which is right while that holds.

Cost: at most 4 commands an instance a second (`SET`, `SADD`, `SMEMBERS`,
`MGET`, plus an `SREM` when an instance is gone), ~12 for 3 instances,
whatever the number of keys and streams; a hash per key (never deployed)
would have taken ~1600 to 2000 a second at 2026-12-18's numbers (771
keys, at most 819 in 7 days; 331 open streams, at most 377). A snapshot is
~110 to 160 bytes (measured on synthetic keys: 113 idle, 147 typical, 157
at heavy magnitudes), so at ~260 keys an instance writes 30 to 40 KB a
second and reads the other two instances' 60 to 80 KB. At most 2000 keys
an instance per write (up to ~300 KB);
the rest are left out and counted, a different set every second, so
above that no key is reliably shared. Metrics:
`webtor_http_proxy_session_stats_redis_calls_total{op=publish|read,result=ok|error}`,
`webtor_http_proxy_session_stats_unpublished_total`; a failed call logs a
Warn at most once a minute.

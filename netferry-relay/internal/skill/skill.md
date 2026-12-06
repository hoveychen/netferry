---
name: netferry-tunnel
version: 4
description: Use when a website, API, git remote, package registry or other network request is slow, hanging, timing out, reset or failing on a machine running the NetFerry tunnel (desktop app or netferry-tunnel CLI), or when asked which connections went through the tunnel, whether a host was routed direct or via the tunnel, or why a connection closed. Also use when asked to make a host / IP / domain go direct or through the tunnel (add, change or remove a NetFerry route rule), or to compare a destination's speed direct vs through the tunnel.
---

# netferry-tunnel — inspect connections, speed-test routes, edit route rules

NetFerry is a transparent proxy: while it runs, outbound TCP is routed either
through an SSH/mux tunnel or directly, per the user's route rules. The running
tunnel keeps a history of its connections that you can query to diagnose
network problems instead of guessing. It can also measure one destination
direct vs through the tunnel (`speedtest`) and edit the route rules (`rules`).

## Binary

`netferry-tunnel` is usually NOT on PATH (the desktop app bundles it). Use:

```bash
{{BIN}}
```

That path was recorded when this skill was installed. If it no longer exists,
find the binary of the tunnel that is actually running:

```bash
pgrep -fl netferry-tunnel        # macOS / Linux; first field is the pid, then the binary path
```

No running `netferry-tunnel` process means the tunnel is off and there is
nothing to query.

## Subcommands

### `netferry-tunnel conns`

Queries the running tunnel's connection history, including connections that
were blocked or failed to open. Does not need root, but the tunnel must be
running. The history is kept on disk (`conns.jsonl*` in the tunnel's
`netferry/logs` cache directory, ~64 MB, roughly a day or more) and survives
reconnects and restarts. Every output starts with `# history from <time>` —
nothing older than that can be found, so a missing host before that time is
not evidence.

**Keep the output small: aggregate first, then drill in.** A busy machine opens
~100 connections a minute, so listing raw connections over more than a few
minutes floods your context and gets cut by `--limit`. When a list was cut the
header says `# closed (200 of 640 matched; ...)`: narrow the filters or switch
to `--by` rather than raising `--limit`.

Filters (combine freely; they apply to `--by` too):

- `--since <d>` — drop connections that closed before this: a duration (`10m` = 10 minutes ago) or unix ms.
- `--until <d>` — drop connections opened after this. With `--since` it selects a window, e.g. `--since 20m --until 10m`.
- `--host <s>` — host or dst contains `s` (case-insensitive).
- `--route tunnel|direct|blocked`
- `--errors` — only connections that ended with an error.
- `--min-dur <d>` — lasted at least this long (`5s`).
- `--min-bytes <n>` — moved at least n bytes, up + down.

Output shape:

- `--by host|route|error` — one aggregate line per group, most connections first; `--limit` caps the number of groups.
- `--sort open|dur|bytes|first-byte` — `open` (default) is the newest `--limit` connections, oldest first; the others are the top `--limit` by that key, largest first.
- `--limit <n>` — n active and n closed connections, or n groups (default 200, 0 = all).
- `--json` — raw JSON, for jq. Connections: `{"historyFromMs","activeMatched","closedMatched","active":[...],"closed":[...]}`; groups: `{"historyFromMs","groupBy","total","groups":[...],"omitted"}`.
- `--port <n>` — stats server port; normally found automatically ($NETFERRY_STATS_PORT, then the port cache).

```bash
netferry-tunnel conns --by host --since 30m                  # what talked to what, one line per host
netferry-tunnel conns --by error --since 30m                 # which failure modes, how often
netferry-tunnel conns --host anthropic --since 10m --sort first-byte --limit 10   # slowest to answer
netferry-tunnel conns --since 1h --min-dur 30s --sort dur --limit 20              # long-lived / hung
netferry-tunnel conns --route direct --by host --since 1h    # what bypassed the tunnel
```

Group line format (`--by`):

```
<n> conns [active=<n>] [err=<n>] up=<tx> down=<rx> [no_reply=<n>] [first_byte=<p50>/<p95>] max_dur=<d> last=<time> <key> [top_err="..."]
```

- `no_reply`: closed connections that sent bytes but received none.
- `first_byte`: median / 95th percentile time to the first received byte.
- `last`: open time of the newest connection in the group; `top_err`: its most frequent error.

Connection line format:

```
<opened> dur=<d> <route>[#tunnel] up=<tx> down=<rx> [first_byte=<d>] [last_rx=<t>] <host> (<ip:port>) [err="..."]
```

- `route`: `tunnel` (with `#N` when several tunnels run), `direct`, or `blocked`.
- `first_byte`: time from open to the first byte received — high values mean a slow server or tunnel.
- `up=... down=0B` with a long `dur`: the request went out but nothing came back.
- `err`: why it closed. Errors reported by the remote end (e.g. the server could
  not dial the destination: DNS failure, connection refused, timeout) show up
  here too, so you can tell a remote dial failure from a local one.
- Timing is per TCP connection. Requests sharing one keep-alive / HTTP/2
  connection are not split apart, and URL paths are never visible (TLS): a
  host's traffic cannot be split by endpoint.

If the command says the running tunnel "predates" a flag, the tunnel binary is
older than this CLI; fall back to `--since`/`--host`/`--errors` or ask the
user to reconnect.

The same data is served at
`GET http://127.0.0.1:<stats-port>/connections?host=&since=&until=&route=&min_dur=&min_bytes=&errors=&sort=&group=&limit=`
(`group=` is the CLI's `--by`, `min_dur=` takes a duration).

### `netferry-tunnel speedtest <host|IP|host:port|URL>`

Asks the **running tunnel** to reach one destination twice — directly and
through the tunnel — and prints both side by side. The tunnel process does the
measuring because a connection you open yourself (curl, ping) is captured by
the transparent proxy and always takes the current route: **never use your own
curl timing as "direct" while the tunnel runs.** Route rules are ignored here;
each mode is forced. Needs the tunnel connected; no root.

- Ports 80/443 and URLs get an HTTP GET (TLS for 443/https); other ports wait
  2s for the server to speak first.
- Only a URL target measures download throughput (`--duration`, default a few
  seconds, max 30s). For a bandwidth decision pass a URL that serves a large
  file; for a latency decision a bare host is enough.
- Flags: `--target-port <n>` (default 443; `host:port` also works),
  `--mode direct,tunnel`, `--duration 5s`, `--json`, `--port` (stats port, as
  in `conns`).
- Columns: `DNS` (direct only), `CONNECT` (direct only — the tunnel does not
  acknowledge the remote connect, so it is folded into its TLS / FIRST_BYTE),
  `TLS`, `FIRST_BYTE` = total time from start to the first response byte — the
  one latency number comparable across modes — `HTTP`, `DOWNLOAD`, `RATE`.
- `verdict:` names the faster mode (`similar` when within 20%), based on
  download rate when measured, otherwise first byte.
- A failed mode shows `FAIL:<stage>` (dns / connect / tls / request /
  response / download) plus a `# <mode>: error[...]` line; `tunnel server:`
  errors mean the remote end could not reach it. A failing direct mode often
  means the destination is blocked locally — that alone is a reason to keep it
  on the tunnel. `certError` on direct only may mean interception.
- Exit code 1 only for a bad request; one mode failing still exits 0.
- It measures once: if the two are close, run it again before concluding.
- Direct DNS uses the system resolver, which the tunnel's DNS capture may still
  send through the tunnel, so `DNS` is what a direct-routed app would see, not
  pure local DNS. Only one speedtest runs at a time (409 otherwise).
- Speedtest connections are not recorded in `conns`.

```bash
netferry-tunnel speedtest github.com                              # latency: TCP/TLS/first byte both ways
netferry-tunnel speedtest https://speed.cloudflare.com/__down?bytes=50000000 --duration 8s   # bandwidth
netferry-tunnel speedtest 10.0.0.5:5432                           # non-HTTP port: banner / connect only
```

### `netferry-tunnel rules list|add|rm`

Reads and changes the per-host route rules. Changes are saved to the desktop
app's `rules.json` (the desktop UI picks them up) **and** pushed to the running
tunnel, so they apply to new connections at once — existing connections keep
their old route. **This changes the user's live network: only add / remove a
rule when the user asked for it, and tell them what you changed.**

- `rules list` — per-host rules, rule groups (first match wins), final route,
  and whether the running tunnel uses the same table (`in sync` / `OUT OF
  SYNC` with the differences). `--json` for parsing.
- `rules add <target> <direct|tunnel|blocked>` — add or replace one rule.
- `rules rm <target>` — remove one rule.
- `<target>`: exact host (`example.com` — the apex only), wildcard
  (`*.example.com` — every subdomain, **not** the apex; add both to cover a
  whole site), or a single IP (`1.2.3.4`, `2001:db8::1`). CIDR ranges are not
  supported.
- Precedence: per-host rules > rule groups > final route.
- Flags: `--rules-file <path>` (default: the desktop app's data dir, e.g.
  `~/Library/Application Support/com.hoveychen.netferry/rules.json`;
  `$NETFERRY_DATA_DIR` overrides it), `--port` (stats port).
- `tunnel: not running` — saved, applies on next connect. `note: no
  rules.json` — the tunnel runs without the desktop app; only the live table
  changed and is lost on restart.

### `netferry-tunnel install-claude-skill`

Installs or updates this skill into `~/.claude/skills/netferry-tunnel/SKILL.md`,
recording the binary's current path. `conns`, `speedtest` and `rules` also re-run it automatically when
the installed copy is older than the embedded `version:`.

## Diagnosing a failing request

1. Reproduce the request (or note when it failed), and check `# history from`
   covers that time.
2. `netferry-tunnel conns --by host --since 10m --host <hostname>` — how many
   connections, errors, no-reply, first-byte latency. Drop `--host` to compare
   with everything else.
3. No group for the host at all: the traffic did not reach NetFerry (excluded
   subnet, IPv6, UDP other than DNS, or the app uses its own proxy).
4. `netferry-tunnel conns --by error --since 10m` — are failures specific to one
   host, or is everything through the tunnel failing?
5. Only then list individual connections, narrowly:
   `--host <hostname> --errors --since 10m`, or `--sort first-byte --limit 10`.

## Deciding whether a host should go direct or through the tunnel

1. See how it is routed now: `netferry-tunnel conns --host <host> --by route --since 1h`
   (no history: it has not been used recently; `rules list` shows the rules).
2. Measure both ways: `netferry-tunnel speedtest <host>` for latency, plus a
   URL on that host serving a large file when bandwidth matters. Repeat once
   if the numbers are close.
3. Report the numbers to the user with your recommendation — direct fails or
   is much slower: keep it on the tunnel; tunnel clearly slower and direct
   works: suggest `direct`; within ~20%: usually no rule needed.
4. Only when the user agrees: `netferry-tunnel rules add <target> <route>`
   (both `example.com` and `*.example.com` for a whole site; check which
   hostnames the app really uses with `conns --by host`).
5. Verify: make a fresh request, then
   `netferry-tunnel conns --host <host> --since 2m --by route` should show the
   new route, and `rules list` should say `in sync`.

## Notes

- The source of this file is `netferry-relay/internal/skill/skill.md` in the
  netferry repo. The installed copy is overwritten by `install-claude-skill`;
  edit the source and bump `version:` instead.

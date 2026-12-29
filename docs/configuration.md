# Configuration

The plugin's settings sit under `plugins.configs.claude-seat-pacer` in
CLIProxyAPI's config file. A Plugin Store install writes that block with
`enabled: true`; a manual install needs it written by hand.

```yaml
server:
  host: "127.0.0.1"        # optional: keeps the proxy off the network

management:
  secret-key: "<a long random string>"   # the status page asks for this

plugins:
  enabled: true
  dir: "~/.cli-proxy-api/plugins"
  configs:
    claude-seat-pacer:
      enabled: true
```

- This is the layout CLIProxyAPI 8.0 introduced. Before 8.0, `server.host` is
  a top-level `host` and `management` is `remote-management`, and 8.0 still
  reads that layout.
- CLIProxyAPI ships with plugins off. `dir` expands a leading `~/`; a relative
  path resolves against the host's working directory, which isn't your home
  directory when the host runs as a service.
- The status page reads through the management API, which the host serves only
  once `management.secret-key` is set (`remote-management.secret-key` before
  8.0).
- The host offers each request only to the highest-priority credentials it
  can currently use, and the plugin paces conversations across the seats in
  that tier. Give the seats you want paced together the same `priority`; a
  seat on a lower priority takes requests only while no seat above it can
  take them.
- On CLIProxyAPI 8.1.1 and newer, the plugin can run beside another scheduler
  plugin, such as one for Codex accounts. The host asks scheduler plugins in
  order of their `priority` in `plugins.configs`, highest first, then by plugin
  id; each declines the requests it doesn't route, the next one gets them,
  and the host's own selector routes what every one declines. This plugin
  declines every request that isn't for Claude, so the order matters only when
  two scheduler plugins would both route the same request. Before 8.1.1 the
  host asks only the first scheduler plugin in that order, and a second one
  routes nothing.
- A seat is named by its credential's `note` (set on the auth-file card in the
  Management Center, or as a `note` key in the file), or else by its account
  email, masked to `y…@example.com`.

## All settings

These keys go under `claude-seat-pacer:`. Every key is optional;
`landing-target`, `affinity.ttl` and `poll-interval` are the ones worth tuning.
The host applies changes live. Changing `affinity.ttl` or `max-sessions` while
the plugin runs clears the bindings: each open conversation gets a fresh pick,
and one that lands on another seat loses its prompt cache once. The pace
settings can also be tried and saved from the status page's Tune the plan
fold, which previews the ranking before it saves.

```yaml
      providers: [claude]       # only claude is supported; any other entry is ignored with a warning
      models: []                # model ids the plugin routes; empty means all
      affinity:
        enabled: true           # false picks every request afresh and binds nothing
        ttl: 1h                 # idle time before a conversation's binding expires
        subagents: true         # a subagent on the same model with no live binding joins its parent conversation's seat
        max-sessions: 65536     # bindings held before the least recently seen is dropped
        persist: true           # keep live bindings across a plugin update or host restart
      pace:
        shape: linear           # linear, power, sigmoid or points
        points: []              # points shape only: "day:percent" over a 7-day week, each optionally smooth (default), straight, step, or "via day:percent [pull N]"
        curve-exponent: 1.0     # power shape only, and selects it when shape is unset; above 1 holds back early
        steepness: 8.0          # sigmoid shape only
        landing-target: 1.10    # 1.10 finishes ~9% early (linear), 1.0 at the reset; 0 < x <= 4
        hold-at-full: false     # true holds the plan at 100% once it gets there; false lets it rise to the landing at the reset
        weekly-weight: 1.0      # weight of the all-models weekly window
        scoped-weight: 0.5      # weight of a model-family weekly window
        session-weight: 0       # 5-hour window weight on a seat with a weekly cap; a seat with no weekly cap on the model weighs it 1
      quota:
        poll-interval: 2m       # usage-endpoint read cadence; below 30s falls back to the default
        request-timeout: 10s    # one usage read; at most 1m
        max-staleness: 15m      # a reading older than this makes the seat ineligible; at least twice poll-interval
        persist-history: true   # keep history.json (utilization history, last readings) across host restarts
        usage-url: https://api.anthropic.com/api/oauth/usage
      web:
        enabled: true           # serve the status page
        history-limit: 500      # routing decisions kept for the page; 1 to 10000
        socket: false           # with enabled, serve the read-only local API on api.sock (macOS and Linux); see Local API
```

Durations take Go syntax (`30s`, `2m`, `1h`). A weight above 100, a
`request-timeout` above 1m or a `history-limit` above 10000 runs at that
bound, and the status page says so, as it does when a `max-staleness` you set
is under twice `poll-interval` and runs at twice it. A negative weight counts
as 0, and any other out-of-range value falls back to its default. `usage-url`
receives every seat's token, so it must be `https` to `api.anthropic.com`, or
`http` to a loopback host; anything else runs at the default, with a
status-page warning. Each read adds `cedar_ember=1` and `skip_spend=1` to
the URL's query where it does not set them already, asking for the seat's
limit resets and leaving out its spend. A reset used from the status page
goes to the same host. A block that doesn't parse loads the plugin disabled:
the host log carries the parse error, and the status page says only that the
plugin is disabled.
`affinity.override-threshold` and `pace.hysteresis-margin` are no longer
settings: a bound conversation stays on its seat however far another seat is
behind its plan, and the status page warns while the block still sets either.

The Management Center saves each field as a top-level dotted key, such as
`affinity.ttl: 2h`, which wins over the nested form. When the two disagree the
status page names the dotted key; remove one.

## A plan of your own

`shape: points` draws the plan through points you choose. The status page's
Tune the plan fold is the easy way to make one: drag points on the chart and
it writes the list for you. By hand, it looks like this:

```yaml
      pace:
        shape: points
        points: ["0:0", "3:30", "5:100 straight", "7:110 straight"]
```

Each entry is `day:percent`: a day of a 7-day week and the share of the quota
the plan reaches by then. A 5-hour window follows the same curve, scaled to
its length. After the percent, say how the curve runs into the point:

| Entry | Stretch into the point |
|---|---|
| `"5:100"` or `"5:100 smooth"` | a smooth curve that never overshoots its neighbours |
| `"5:100 straight"` | a straight line |
| `"5:100 step"` | holds the earlier value until day 5, then steps up |
| `"5:100 via 4:20"` | bends toward day 4 at 20% |
| `"5:100 via 4:20 pull 2"` | bends harder: pull runs from 0.1 (nearly straight) to 10, 1 when left out |

A curve that starts after day 0 starts there at 0%, and one that stops before
day 7 holds its last value to it. The last point is the landing, so
`landing-target` and `hold-at-full` do not apply, and a flat run at 100%
holds.

The plugin runs the linear shape instead, with a status-page warning, when
the list is empty or any entry breaks these rules:

- days rise from point to point, and percents never fall;
- no day is past 7, and no percent above 400;
- the curve does not start above 0% on day 0;
- at most 16 points, counting the ends the plugin adds;
- each entry reads as the table shows;
- a guide lies inside the box its stretch's two points span, and never on the
  point at day 0;
- an entry names a stretch kind (`smooth`, `straight`, `step`) or a guide,
  not both;
- a pull is from 0.1 to 10.

`points` must be a YAML list. A single string, such as `"0:0, 7:110"`, fails
the whole block's parse like any value of the wrong type, and the plugin stays
off with a warning.

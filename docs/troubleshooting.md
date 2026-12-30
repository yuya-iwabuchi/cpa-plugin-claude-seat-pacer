# Troubleshooting

Most problems show up first as a warning on the [status page](status-page.md).
The entries below start from what you see.

## Install and access

**The host does not list the plugin.** Plugins are off by default: set
`plugins.enabled: true` and point `plugins.dir` at the directory above
`<goos>/<goarch>/`. The plugin id comes from the library filename minus
its extension and `-v<version>`, and the config block, routes and history
directory all carry it, so keep the library's file name.

**An Intel Mac host crashes or logs `cliproxy_plugin_init returned 1`.**
Either the plugin is older than v0.2.1, which corrupts the host's Go runtime
on Intel Macs, so update it, or another Go plugin is loaded beside this one,
which an Intel host cannot run; remove one of them.
[Install](install.md#other-ways-to-install) says why.

**The page says the management API is off (HTTP 404).** The host serves the
management API only once `management.secret-key` is set
(`remote-management.secret-key` before 8.0). Set it, restart the host, and
enter that key on the page.

**The page keeps asking for the key.** The key is kept per browser tab. A 401
means the host did not accept the key; a 403 names its reason, either remote
management being off for a connection from another machine, or the address
being locked out for 30 minutes after five failed tries, a lock the Management
Center shares.

**`history.json` shows up under Auth Files.** The host loads every `.json`
file under its auth directory as a credential, and the plugin's data
directory sits there by default. It is the plugin's history, not a
credential; deleting it there deletes the history.

## Configuration

**The page warns that the plugin is disabled.** Either the block sets
`enabled: false`, or it does not parse, which loads the plugin disabled with
defaults; the host log carries the parse error. Fix the YAML; the host applies
the fix live, without a restart. A `pace.points` written as one string rather
than a YAML list does this too.

**The page warns about a setting.** A value past its upper bound runs at the
bound, a `max-staleness` under twice `poll-interval` runs at twice it, a
`usage-url` that is not Anthropic or loopback runs at the default, a
`points` list the plugin cannot use runs the linear plan, and a dotted key
that disagrees with its nested twin wins over it. `affinity.override-threshold`
and `pace.hysteresis-margin` are no longer settings and only raise a warning;
remove them. The warning names the key; [Configuration](configuration.md) has
the bounds.

## Routing

**The routing log stays empty under live traffic.** The plugin is never asked
to pick. Either the host runs in home mode, which skips scheduler plugins
entirely, or another scheduler plugin comes first, by plugin priority, then
id. Before CLIProxyAPI 8.1.1 the host asks only that one; newer hosts ask the
next when it passes. Nothing the plugin receives says which, so the page
cannot warn about it.

**Every new conversation lands on one seat.** Check the
[serving tier](status-page.md#priority-tiers) first. That seat may be alone on
its tier, or the only one there the host can still use. To spread conversations
across seats, give them the same `priority`. If a fallback tier is serving, the
headings of the tiers above it say why.

One seat can also rank first by design. A boost for the model or for all models
puts a seat first until the boost ends. A seat with no weekly cap on the model
outranks every unboosted seat with a cap. And a seat with no 5-hour limit can
be the only one with room while the others wait out a full 5-hour window. Look
below the Seats chart for active boosts and in Current window for usage
limits.

**A seat shows as ineligible.** The page gives the reason on its row:

- **full** or **refused**: Anthropic reports the window full or refused a
  request on it. The seat comes back at the window's reset, or earlier if a
  later reading shows room.
- **not read yet**, **usage read failing** or **reading too old**: the plugin
  has no reading for the seat, or none newer than `max-staleness`. Check the
  poll warning for why, then wait one `poll-interval` or press Sync all
  seats in the Live menu.
- **no window applies**: the seat's windows cap other model families only.
- **bad reading**: the usage endpoint reported a value that is not a number.
- **held by host** or **host disabled**: the host has the seat in a cooldown
  that covers every model, or disabled.
- **paused**: you paused the seat from its menu. It comes back when the pause
  ends, or when you end it with **Off**.
- **at ceiling**: a window bearing on the request stands at the level you set
  for it. The seat comes back when that window resets, or when the level
  ends or you clear it.

**A seat whose quota came back early still gets no requests.** The host keeps
the cooldown from the 429 the seat had until the reset that 429 named. When
that cooldown ends at the reset the plugin saw refused, the plugin ends it
within a poll or two of a usage read showing the quota back, or no longer
reporting the refused window, as when a plan drops its 5-hour limit. The page
warns when it cannot: on a host older than 8.0.12, when the reset fails, or
when the host cools the seat to the same deadline again within an hour. In
that last case, using a limit reset on the status page lets the plugin ask
once more. The plugin cannot see a reset used on Anthropic's site. If the
warning persists, or for a cooldown the page does not mention, reset the seat
with `POST /v0/management/reset-quota {"auth_index": …}`, or restart the host,
which drops every cooldown unless `routing.cooldown.save-cooldown-status`
(`save-cooldown-status` before 8.0) is on.

## Usage reads

**The page warns that the usage endpoint is throttled.** The endpoint limits
how often one caller reads it, across every seat at once, so a sweep that
lands soon after another is refused. The plugin takes refusals on two seats
in a row as this throttle and stops the sweep there; a refusal on a seat
whose access token has run out, or whose login the host lists revoked, does
not count. Each seat keeps its last reading, and routes on it until it is
older than `max-staleness`; the next poll reads again. A `poll-interval`
shorter than the default, or Sync all seats pressed repeatedly, makes this
more likely.

**The page warns that a quota poll is failing.** The warning names the seat
and a category:

- `auth`: Anthropic refused the seat's token (401). A seat whose login has
  expired gets a login card instead; see below.
- `forbidden`: the seat's account has no access to the usage endpoint (403).
- `rate-limited`: the endpoint refused this seat on its own, outside the
  throttle above, or refused it during that throttle before it had a reading
  to fall back on.
- `transport` or `timeout`: the host could not reach Anthropic, as behind a
  VPN, proxy or DNS problem. Every seat usually shows it at once.
- `bad-status`, `bad-json` or `oversize`: the endpoint answered with
  something the plugin could not read. It retries at the next poll.

A busy seat stays eligible through failing reads, because the headers on its
responses keep its reading fresh; an idle one goes stale.

**The page warns that the credential listing is failing.** The host could
not list its credentials, or listed no Claude credential, as when its auth
directory is unreadable or holds no Claude login yet. The plugin keeps its
seats' last readings and tries again shortly.

## Logins

**A seat reads "login expired", or a card says "login failing".** The seat needs a
new Claude login. Use the card's **Log in** button, or
`cliproxyapi -config <the host's config> -claude-login` on the host. [Status
page](status-page.md#warnings-and-logins) explains each card.

**Every seat shows an overdue renewal at once.** The host most likely cannot
reach Anthropic; the logins are fine and renew once it can.

## Boosts, pauses and ceilings

**The page warns "boosts, pauses and ceilings not saved to disk".** The
plugin could not write `boosts.state`, in the host's data directory beside
the usage history, as when the disk is full or the directory is read-only.
Boosts, pauses and ceilings still apply, but a host restart before a save
succeeds loses the changes made since the last one. The plugin tries the save
again at each usage poll, and the warning clears once it succeeds. The
warning's detail mark holds the write's error.

**Off says the pause, boost or level "has changed since it was read".**
Another tab or client changed that setting after the menu read it, so the
plugin kept it. The menu now shows the setting in force, and Off again ends
that one.

**Save says a change "got no reply".** The request may have reached the
plugin, so the menu waits for the next reading and says whether the seat
took it. "May not have saved" means the page could not read the seat again:
check it before saving again, since saving 1 hour or 4 hours again starts
that span over.

**The page warns "boosts, pauses and ceilings could not be read".** The plugin could
not read `boosts.state` when it started: the file names a newer format, as
one a newer plugin version wrote does, or reading it failed, as when its
permissions shut the host's user out. The plugin leaves the file exactly as
it is and starts with no boosts, pauses or ceilings, and routes as it would
with none. Boosts, pauses and ceilings you set now apply until the plugin is updated or
reinstalled or the host restarts, and the plugin writes none of them to the
file. Once the file is readable again, the plugin reads it at its next
config reload, such as saving its settings in the Management Center, keeps
the changes made since it started on top of the file's, where a boost set
later wins on a seat with one in both, and saves the result. An update,
reinstall or host restart instead starts from the file alone. The warning's
detail mark holds the read's error.

**The page warns "boosts file could not be read and was moved aside".** The
file did not parse, or named a format no current version writes. The plugin
renamed it to the name the warning gives, `boosts.state.corrupt-<unix-ts>`
beside it, with `-1`, `-2` and so on added when that name is taken. When
the plugin found this as it started, it started with no boosts, pauses or
ceilings, and the next change writes a fresh file: set them again
from the status page. When it found this at a config reload after it could
not read the file at start, as the warning then says, the file's boosts,
pauses and ceilings are gone, and the changes made since the plugin started are kept
and saved to a fresh file: set again only what the old file held. The
warning stays until the plugin next starts.

## Local API

**The page warns "local API not served".** The plugin could not bind
`api.sock`. Typical causes: the socket's path is longer than 103 bytes, which
a long home directory can cause; the data directory belongs to another user;
or another process already serves on that path. The plugin tries again on its
next usage read. [Local API](local-api.md) covers turning it on.

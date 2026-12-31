# How it picks

Every new conversation goes to the eligible seat furthest behind its weekly
plan, and then stays on that seat. A boosted seat goes ahead of the ranking,
and so does a seat with no weekly cap on the requested model, which is paced
against its 5-hour window instead.

## The plan

Each weekly window gets a plan: how much of the quota the seat should have
used by now. On the default linear shape the plan rises from nothing at the
window's start, reaches the full quota about nine-tenths of the way through
the week (about 15 hours before the reset), and keeps rising to 110% at the
reset (`landing-target: 1.10`).

A seat's **cost** on the status page is how far ahead of its plan it is,
negative while it is behind, and the lowest cost takes the next new
conversation. The cost counts the all-models
weekly window in full and, for a model with a weekly window of its own (Fable,
say), that window at half. On a seat with a weekly cap, the 5-hour window can
make the seat ineligible but adds nothing to the cost by default: it resets
several times a day and nothing in it carries over.
[The 5-hour line](#the-5-hour-line) makes it count.

The plan rising past 100% is deliberate. Any quota a seat still holds near
its reset puts it behind its plan, and past full the gap keeps growing as the
reset nears, so a seat with a little left that expires in hours goes ahead of
a mid-week seat further behind. `landing-target: 1.0` plans each seat to
finish exactly at its reset instead, and `hold-at-full: true` holds the plan
at 100% once it gets there. A full seat takes nothing either way.

Why a plan rather than a simpler rule: sending everything to the seat that
resets soonest looks only at the clock, and keeps feeding a nearly spent seat
while one with most of its week unused waits. A fixed usage cutoff looks only
at the meter, and wastes whatever sits above the cutoff. A plan weighs both,
and the seat furthest behind it is the one most at risk of reaching its reset
with quota left.

The plan's shape is yours to change: `power` and `sigmoid` curves, or a curve
through points of your own (`shape: points`). The status page's **Tune the
plan** fold edits the curve on the chart and previews the new ranking before
it saves; [Configuration](configuration.md#a-plan-of-your-own) gives the
syntax. For an even spread, disable the plugin: the host's own strategy,
round-robin by default, takes over.

### The 5-hour line

The 5h line makes new conversations less likely to land on a seat whose
5-hour window is filling fast. If the window fills and Anthropic refuses
requests, the seat's conversations have to move. Each loses its prompt cache.

The line is off by default (`session-weight: 0`). A full window or a refusal
still makes a seat ineligible. Set `session-weight` to `1` to turn the line
on at the recommended weight.

The line starts at 10% when the window opens and rises 16 points an hour to
90% at its reset. Each point of use over the line adds `session-weight` points
to the seat's cost. At or under the line, cost stays the same.

An hour in, the line is at 26%. A seat at 45% is 19 points over. If it is
18.6 points behind its weekly target and `session-weight` is `1`, its
Standard cost is −18.6 + 19.0 = +0.4.

The line never makes a seat ineligible or moves a conversation. A seat over
the line can still go first if its cost is lowest. Conversations already on
the seat can still fill its window.

A seat near its weekly reset does not always go first. The default weekly
plan ends at 110%. Half a day before reset, a seat with 5% of its weekly
quota left is about 7 points behind its target. At 8 points over its 5h line
and `session-weight: 1`, its cost is about +1. An unused seat at 0 goes
first. A weekly plan that rises steeply at the end keeps the seat near its
reset first.

If a seat has no weekly cap for a kind of request, the 5h line does not apply
to those requests. The seat's 5-hour use is compared with the weekly plan
squeezed into five hours.

## Who goes first

The serving tier is the highest `priority` for which CLIProxyAPI offers a seat
that is neither paused nor at its [ceiling](#ceilings). Even if every seat on
that tier is full or Anthropic has refused it, the tier keeps serving until
CLIProxyAPI stops offering those seats after a refused request.

The plugin chooses among the eligible seats on the serving tier in this order:

1. A seat **boosted** for the requested model, until its boost ends.
2. A seat with **no weekly cap** on the requested model.
3. Every other seat, lowest cost first.

A subagent joining its parent's seat skips the ranking altogether; see
[Keeping a conversation on its seat](#keeping-a-conversation-on-its-seat).

### Seats with no weekly cap

Some seats, including some Team seats, report no all-models weekly window,
only a 5-hour window and a Fable weekly window. On a model outside Fable such
a seat has no weekly quota to lose: its 5-hour window is its only quota, and
it comes back several times a day. Every eligible seat with no weekly cap
goes ahead of every capped seat that is not boosted, so a capped seat takes a
new conversation for that model only while no uncapped seat can. Once an
uncapped seat has room again after its 5-hour reset, new conversations go
back to it; a conversation already bound to a capped seat stays there.

Among uncapped seats, the one furthest behind its plan on the 5-hour window
goes first, whatever the weights. A seat whose 5-hour window has not opened
yet is neither behind nor ahead. On Fable these seats have a weekly cap like
any other and are paced the usual way.

No setting controls this. It follows each seat's latest usage read: a seat
whose read or responses report an all-models weekly window is paced like any
other, and a seat the plugin knows only from response headers is always
treated as capped.

### Plans with no 5-hour limit

A seat whose usage read reports weekly windows and no 5-hour window, as a
plan with no 5-hour limit does, is ranked on its weekly windows alone. It
stays eligible while seats with a 5-hour limit wait out a full one. With a
`session-weight` above 0, a seat over its 5h line carries a cost this one
never does. A refusal of the 5-hour window it had before ends at the first read
that no longer reports the window, and the plugin then ends the host's
cooldown from that refusal as it does after an early reset.

## Boosts

Boost a seat from its menu on the status page's Seats chart, which the
sliders at the end of its row open: for an hour, for four hours, until its
next reset, or until you clear it. While a boost lasts, the
boosted seat takes every new conversation it is eligible for, other than a
subagent joining its parent's seat. Two boosted seats are ranked against each
other as usual, and setting a new boost on a seat replaces its live one.

A boost covers every model, or one model family's requests alone: a seat
boosted for Fable goes first for Fable requests and keeps its usual rank for
every other model. A seat holds one boost at a time, so a boost on another
family replaces the live one too.

"Until its next reset" follows one window: for a boost on one family, that
family's weekly window when the reading names its reset; otherwise the
all-models weekly window, else the model-family weekly window that resets
soonest, else the 5-hour window while its reset lies ahead. The menu names
which in the option's tooltip, and greys the option out when the seat's
reading names no reset. A weekly reset the reading names as passed counts as
the next reset on its weekly cycle, whole weeks after it.

The span ends at that reset, or earlier when the window resets early, as when
someone uses one of the seat's limit resets on claude.ai, in Claude Code or
from the status page. The plugin takes the window to have reset when its
usage reads 5% or under after a fall that a second reading confirms, within
a poll or two of the reset. A reset that gives back only part of the window
and leaves it above 5%, as a Fable reset can do to the all-models weekly
window, leaves the span running.

A boost changes only the order of the eligible seats on the serving tier. It
never moves an existing conversation or makes a full or refused seat eligible.
A boost on a lower tier waits until that tier takes over. Boosts, live and
ended, are kept in `boosts.state` and survive a plugin update or host restart;
the status page warns while that file cannot be written, and while it cannot
be read, when the plugin leaves the file as it is and saves no change.
[Troubleshooting](troubleshooting.md#boosts-pauses-and-ceilings) covers both.
A seat's boosts are dropped once two host listings in a row leave the seat
out.

## Ceilings

A ceiling keeps a seat from being used past a level you choose, such as a
seat whose owner wants some of its quota left for their own use. Set it from
the seat's menu on the status page, as a level on any of the seat's windows
(the 5-hour window, the all-models weekly window, or a model family's weekly
window), each in whole percent from 1 to 99. Once a window bearing on a
request reaches its level, the plugin treats the seat as unusable for that
request: a level on the Fable window holds the seat off Fable requests only.

While a seat is at its ceiling, it takes no new conversation, and a subagent
does not join its parent there. Unlike a seat that is merely full, a
conversation already bound to it moves to another seat on its next request,
even though the move costs that conversation its prompt cache. A boost does
not lift a ceiling.

The plugin never picks a seat at its ceiling. When every seat on a priority
tier is paused or at its ceiling, the next tier down takes over. A ceiling on
a model family's window, such as Fable's, moves only that family's requests
down.

The plugin paces the fallback tier just like the top one: new conversations go
out in [the same order](#who-goes-first), and each conversation stays on its
seat. When a seat on a higher tier is free again, each conversation moves back
up on its next request and loses its prompt cache. A ceiling close to a seat's
current use can move conversations down and up again as readings cross it.

When every seat on every tier is paused or at its ceiling, requests go to
another Claude credential, such as an API key, if the host has one. Otherwise
the plugin declines and asks CLIProxyAPI to exclude those seats. From 8.0.71,
CLIProxyAPI honours the exclusion and the request fails because no seat is
available. Older versions can still pick an excluded seat.

The plugin can also pick an API key set in CLIProxyAPI's config, when no seat
on the key's tier is free and no higher tier is serving. The host doesn't list
such a key as a seat, so the status page and the local API leave it out. A
conversation that starts on one stays there until a higher tier is free, so
give paid keys a lower `priority` than your seats.

Each level lasts the span you pick for it: an hour, four hours, until that
window's next reset (early resets included, as for a [boost](#boosts)), or
until you clear it. A window holds the seat off until its
level ends or the window resets, whichever comes first; a window whose reset
has passed holds nothing, whatever its last reading says, so a seat held by
its 5-hour window comes back within hours. Ceilings are kept in
`boosts.state` beside the boosts, survive a plugin update or host restart
under the same warning, and are dropped once two host listings in a row
leave the seat out.

A ceiling governs only the requests that go through the proxy. Anything else
signed in to the same account, such as the Claude apps or Claude Code signed
in directly, still uses the seat's quota, and the plugin cannot stop it.

## Pauses

A pause stops the plugin using a seat for a while, whatever its windows read,
as when its owner wants the account to themselves. Pause a seat from its menu
on the status page: for an hour, for four hours, until its next reset (the
reset an all-models boost's "until its next reset" ends at, early resets
included), or until you end it. A new pause on a seat replaces its live one.

A pause applies to every request the plugin picks a seat for. A paused seat
takes no new conversations, a subagent cannot join its parent there, and an
existing conversation moves on its next request. The plugin declines a request
pinned to a paused seat and asks CLIProxyAPI to exclude that seat.

The same [fallback rules and host version limits](#ceilings) apply as for a
ceiling. A pause has no effect in home mode, when another scheduler plugin
picks first, or when you use the account outside the proxy.

A boost on a paused seat stays set, and acts again if it is still live when
the pause ends. Pauses are kept in `boosts.state` beside the boosts and
ceilings, survive a plugin update or host restart under the same warning,
and are dropped once two host listings in a row leave the seat out.

## When a seat is ineligible

A seat takes no new conversation for a model when:

- Anthropic has refused a request on a window covering the model's family,
- such a window reads full, or not as a number,
- no window covers the model's family,
- the plugin has no reading for it at all: no usage read has succeeded and no
  response has reported its windows, or
- its reading is older than `max-staleness` (15 minutes by default), or
- a window covering the model's family has reached the seat's
  [ceiling](#ceilings), or
- the seat is [paused](#pauses).

A seat refused or full on a window takes no new conversation for the models
that window caps until a later reading shows room on it.

## Where the readings come from

The plugin sends no probe requests. A seat's reading comes from two sources:

- **The usage endpoint.** It reports each window the seat has: the 5-hour
  window, the all-models weekly window and each model family's weekly window,
  plus any limit resets the seat holds. The plugin reads it for every seat
  each `poll-interval` (two minutes by default), again a few seconds after
  each reset, and when you press Sync all seats on the status page.
- **Response headers.** The rate-limit headers on every response your own
  requests get update the 5-hour, weekly and Fable weekly windows and record
  any refusal. The seat taking new conversations closes its gap as it works,
  and once another seat outranks it, new conversations go there.

Because headers count as a reading, a busy seat stays fresh even while its
usage reads fail; an idle one goes stale after `max-staleness`. The usage
endpoint limits how often one caller reads it: when two seats in a row are
refused, the sweep stops, and every seat it has not reached keeps its last
reading until the next poll. A refusal on one seat alone leaves the sweep
going, and so does any refusal on a seat whose access token has run out or
whose login the host lists revoked.

When a seat's quota comes back early, through a limit reset or a plan change,
the host may still hold it in the cooldown from the refusal it had. On host
8.0.12 and newer the plugin ends that cooldown once a usage read shows the
quota back; on an older host the status page warns instead, and
[Troubleshooting](troubleshooting.md) has the workaround.

## Keeping a conversation on its seat

CLIProxyAPI's own session affinity never binds a conversation a plugin
routes, so the plugin binds each one itself.

**What counts as a conversation.** The plugin takes the first of: Claude
Code's `X-Claude-Code-*` session headers; a `Session-Id`, `X-Session-Id`,
`X-Conversation-Id` or `X-Thread-Id` header; the session id in the body's
`metadata.user_id`; another id field in the body; and finally a digest of the
system prompt's cache breakpoints and the first message. Subagents are
recognised from Claude Code's agent headers or from the agent ids in
`metadata.user_id`.

**Subagents.** A subagent on the same model with no live binding of its own
joins its parent's seat, even a full one, unless that seat has refused the
model, is paused, is at its ceiling or is below the serving tier.

With [the 5-hour line](#the-5-hour-line) on, a subagent ranks like a new
conversation if its parent's seat is over the line and any seat is eligible.
The parent's seat can still win on cost. On a seat with a weekly cap, a full
5-hour window is always over the line and makes the seat ineligible, so new
subagents go to another seat while one is eligible.

Once bound, a subagent keeps its own seat like any conversation, even after
its parent moves.

**Once bound, a conversation:**

- stays on its seat while the host still offers it and no seat on a higher
  tier is free, even when another seat is further behind or its own runs out,
  because the cache hit is worth more than the rebalance;
- moves once its seat is paused or reaches its ceiling, whatever that costs;
- moves when a request on its seat fails, a refusal included, and the host
  retries it on another seat, since the retry no longer offers the failed one;
- otherwise moves after a refusal for its model only when another seat on its
  priority tier can take that model;
- loses its binding once neither it nor, with `affinity.subagents` on, its
  subagents on the same model have sent a request for `affinity.ttl` (an hour
  by default).

Bindings are per model, so a conversation that switches model is placed
separately for the new one. A request the host pins to one seat leaves its
conversation's binding alone.

**Across updates and restarts.** With `affinity.persist` on, the default, the
plugin saves the live bindings when the host stops it and reads them back
when it starts, so a new plugin version or a host restart moves no
conversation. Bindings idle past `affinity.ttl` by then are dropped. While it
runs, the plugin also saves the bindings at a usage poll once they have
changed and five minutes have passed since the last save. When the host
exits without stopping the plugin, as when it crashes or is killed, the
bindings come back as that save left them, and a conversation started after
it gets a new pick. A change to `affinity.ttl` or
`max-sessions` while the plugin runs starts afresh: each open conversation
gets a new pick, and those that land on another seat lose their cache once.

## When no seat is eligible

A conversation still gets one stable seat: first one Anthropic has neither
refused nor reported full, then the one with the fewest live conversations,
never one paused or at its ceiling. A request with no conversation id and no
eligible seat is declined, and the host routes it as it would without the
plugin, leaving out the seats paused or at their ceiling on CLIProxyAPI 8.0.71
and newer.

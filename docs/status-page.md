# Status page

The Management Center gains a "Claude Seat Pacer" entry: a live dashboard of
what the plugin decides and the numbers behind it. The page calls a seat's
plan its target, and ranks the eligible seats by cost: the weighted gap to
target, negative while a seat is behind, so the lowest cost takes the next new
conversation, except that an eligible boosted seat ranks ahead of every other,
and an eligible seat with no weekly cap on the requested model ranks ahead of
every seat with one that is not boosted. While such a seat is eligible on the
serving tier, the ranking splits under "boosted", "no weekly cap", "weekly cap"
and "held off" headings. A seat held off ranks below the eligible seats,
including one the host has disabled ("host disabled") or holds in a cooldown
that covers every model ("held by host", with the time the host lets it back).
A seat whose served models the host cools on their own keeps its rank, since
the host still offers it for other models, and its tooltip names the host
status.

- **Next pick.** The bar across the top names the eligible seat the next new
  conversation lands on, for Standard requests and for each model family with
  a weekly window of its own, or that no seat is eligible. While none is, it
  counts down to the first seat back ("next seat resets in 8m"): the latest of
  the resets and host cooldown holding that seat, among the seats on the tier
  taking requests, or every seat while no tier can. When every seat's login
  has expired, it says so instead, since no reset brings one back. It shows
  how many seats are eligible on each family's tier taking requests and the
  age of the newest reading, and its Sync now button
  reads every seat at once; once it finishes, the next scheduled read is timed
  from it.
- **Seats.** Each seat's windows as bars, the weekly ones against their plan,
  with the gap to target and the time to reset, beside a two-week time axis
  showing each window's current cycle. Where a window's plan has passed 100%,
  its target lies past the end of its meter and bar, which stop at full, and
  shows as a chevron at their end ("target past full"). A window holding its
  seat off, full or refused, is hatched red and marked with a pause, and that
  seat's other windows turn grey, as every window of a seat the host holds
  does. A window with no reset to name says "no open window" where its reset
  would sit. A seat eligible for no family is tinted whole: red, with "takes no
  new conversations" and the time it is back ("no return time known" where
  no hold names one, "login expired" where a sign-in is due), when the
  provider or host holds it; amber, with "not scored" and the reason or the
  age of the reading it is stuck on, when the plugin cannot score it. A seat
  still eligible for some family keeps its plain row. While no seat is
  eligible, the scheduler can still send a new conversation to a seat the
  host offers, preferring one the provider has not refused or reported full
  for the requested model. While no seat can take a Standard request, the
  section's subtitle says so and names the first seat back.
  A seat holding limit resets, which Anthropic grants some accounts to empty
  a window by hand, shows a reset icon after the time to reset of the window
  each kind is for: a full reset on 7d Standard, a family's reset on that
  family's cap, or, on a seat without that window, the first window the
  reset empties. Pointing at it lists each kind with how many are left and
  when they expire, and each window one would empty, reading now and after,
  and the bars mark what it gives back. A reset keeps each window's reset
  time, so what it gives back is spent before that window resets. A Fable
  reset also gives back Fable's part of 7d Standard, which the usage
  endpoint does not report: Fable is capped at half the weekly limit, so the
  page estimates that part as half the Fable cap's reading and marks it as
  an estimate. The section's subtitle counts the pool's resets left by kind.
  Clicking the time to reset opens a dialog that lists each window the reset
  empties, reading now and after, with the time left until that window
  resets, and uses one reset of the kind you pick on that seat once you
  confirm; it cannot be undone. The dialog then reads the seat again up to
  four times over about two minutes, until its usage shows the reset, and
  closes; Continue in background closes it at once and
  leaves the checks running while the page stays open. A read that finds the
  seat held by a cooldown the reset ended asks the host to clear it, as a
  poll does; a host before 8.0.12 cannot, and keeps the seat until the
  cooldown ends, which the page warns about. A claim that may have reached
  the endpoint without its answer reaching the page stays in that browser
  for 15 minutes, or until the seat's reading shows the reset used, and
  using that kind of reset on the seat in that time sends the same claim
  again, which the endpoint answers as it did the first, so the two use at
  most one reset. The dialog also links to Usage on claude.ai, where a reset can be used too; that link cannot pick
  the seat's team, so switch to it there. The plugin uses a reset only when
  you confirm one.
  When seats differ in `priority`, the page groups them by tier, marks the
  tier taking requests as serving, and ranks only its seats. A tier below it
  is marked fallback, and a tier none of whose seats can take requests is
  skipped, with the reason: disabled in the host, held by host, refused by
  the provider, full, or not scored.
  Pointing at a seat's row shows an arrow to the top (⤒) beside the hide
  control; it opens a menu that boosts the seat for an hour, four hours,
  until its weekly reset, or until cleared, and clears a live boost. On a
  seat whose weekly windows name no reset, the reset span reads "until its
  5-hour reset"; on one whose reading names neither a weekly reset nor a
  5-hour reset ahead, it reads "until its reset" and is greyed out, with the
  reason under it. A boosted seat keeps its arrow filled, reads "boosted
  until" in each seat list, and is listed under the chart with a Clear
  button, a seat hidden on the page included.
- **Current window.** Each seat's use of its current window against the curve,
  one window at a time: 7d Standard, each model family's 7-day cap the cost
  weighs, and 5h Standard. A 7-day view lists the seats in its family's ranking
  order, each with where it is headed at its last 24 hours' rate; the 5-hour
  view shows where each seat stands against the limit that can make it
  ineligible, and lists last in its priority tier, marked "no 5h Standard
  limit", a seat whose latest usage read reports no 5-hour window. Pointing
  at a seat shows its gap to the target where the window is paced. Above 100%
  the plot is shaded and the 100% line is ruled "past full", and the
  curve's label names the day it reaches 100% and, on a plan that
  keeps rising, where it lands at the reset. Outside the Tune the plan
  fold, a curve landing above 113% stops the axis just above 110% and
  runs dotted along its top to an arrow at the reset. A stretch in
  which the provider refused the seat, or a window bearing on the line read
  full, is a hatched sleeve in the seat's colour around its line, under every
  seat still taking work: a full seat takes no new conversation, so the
  provider may never be asked to refuse it. A seat held now (refused, full or
  held by host) has a pause in place of its mark's dot, and one the host has
  disabled a cross. A seat's line carries ⤒ in its colour just above the
  line where each of its boosts began, or at the window's start for a boost
  set before it, and glows on its top side for as long as the boost lasted,
  to its mark for a live one: a boosted seat takes every new conversation it
  is eligible for and climbs ahead of its pace. A boost set moments ago puts
  the glyph just above the seat's mark. The glyph's tooltip gives the boost's
  span, and for an ended one how long it lasted and whether it ran out, was
  cleared or was replaced by another boost.
  The Tune the plan fold under the chart edits the plan as a points curve
  (`shape: points` and `points`) and says it in words. Presets (Even,
  Back-loaded, Front-loaded, S-curve) set the points from two knobs, the day
  the plan reaches 100% (day 3.5 to 7) and whether it keeps rising after; past
  that, the curve is yours. While the fold is open, a 7-day chart shows the
  curve's points: drag one, double-click the chart to add one, and select one
  to move it with the arrow keys or remove it with Delete. A selected point
  shows a diamond for the stretch into it: drag the diamond and the stretch
  bends toward it, and the scroll wheel over it or + and − set how hard it
  pulls. The Points table under the form sets each point's day and percent
  exactly and how the curve runs into it: smooth, straight, step or guided,
  with a guided stretch's pull. Undo and Redo, or ⌘Z and ⇧⌘Z (Ctrl+Z and
  Ctrl+Y), step through the fold's edits, a discarded draft included, back
  to the plugin's last plan change. Defaults drafts the plan the plugin runs
  with no pace settings, and Discard drops the draft. A running formula curve
  shows as points and turns into them at the first change. A draft is
  drawn dashed on the 7-day chart, the next new Standard conversation's seat
  under it is named, and the serving seats are ranked for Standard requests
  by it, scored against their current readings, with each move from the
  running order marked, ranked again at each refresh. Save writes only the
  changed settings to the host's config file through the host's own
  plugin-config route: into the block's nested `pace:` mapping where it has
  one, removing any dotted twin of a changed key, and otherwise as top-level
  dotted keys, as the Management Center writes them. The plugin applies them
  within seconds, and no conversation moves.
- **Over time.** One window across the recorded cycles, counting every seat in
  the pool whatever its priority tier. Stacked, the default, piles the seats'
  use into the pool's total against what the pool holds, one full window per
  seat able to spend it, strikes through each seat's refused or full stretches,
  and runs past now to show what comes back at each reset if no more is used.
  Lines draws each seat's use, with each refused or full stretch sleeved as on
  Current window and what ended it, and each boost marked and glowing as
  there, and its side list totals the pool's use in
  seats' worth a week. Both shade the stretches in which every seat was refused
  or full at once, and mark each reset with ↻. On a weekly window, brackets
  over the plot give the pool's use per local day, or per week from Monday once
  days are too narrow to label, and each bracket's tooltip sets that against
  what the pool renews and splits it by seat. If every seat is on the same
  plan, these figures show whether the pool has enough seats, though use
  understates demand while every seat is refused or full. The 5h Standard view
  leaves out a seat whose latest usage read reports no 5-hour window, whatever
  it recorded before, and names it under the list.

  Each section drops its 5h Standard view while a seat it draws has a latest
  usage read reporting no 5-hour window and none of them has one. Over time
  draws no seat the host has disabled, so it can drop the view while Current
  window keeps it.

  <img src="over-time-stacked.png" width="900" alt="The Over time chart in its Stacked form over two weeks of 7d Standard: three seats' use piled into the pool's total under the 300% line of what the pool holds, a bracket over each day with the pool's use, each seat's share inside its band, each band hatched where its seat was full, reset marks where a seat's band falls, and past now each band held until its seat's reset; beside it, what the pool has used of what it holds and what each reset brings back.">

  <img src="over-time-lines.png" width="900" alt="The same chart in its Lines form: each seat's use of 7d Standard against its target over two weeks, with day brackets above and a side list giving the pool's total use, what it renewed and its seats' worth a week, then each seat's total.">

- **Bindings.** The conversations held on each seat.
- **Routing log.** The recent decisions, newest first. Each new pick and each
  move opens to show every seat's cost at that moment.

A seat you hide with the eye beside its name leaves every view, the bindings
and the routing log included, and stays hidden in that browser. A seat the host
has disabled is hidden the same way and returns once the host enables it.
`N hidden · show` under the seats draws every seat again. It shows the
disabled ones only until the page reloads, and never in Over time. Hiding
changes only the page; routing is unchanged.

A warning banner names anything that leaves the plugin inert or degraded, such
as a seat alone on the top priority tier, a seat not read yet, a failing
usage poll, or a seat the host keeps cooled after its quota came back.

The banner leads with a card for each seat whose Claude login needs you:

- **login expired**: the host can no longer renew the seat's token, so it
  serves nothing, and its conversations have moved to other seats.
- **login expired** also covers a seat whose tokens Anthropic revoked, which
  the host stops using at once.
- **login failing**: the seat's token has stayed inside the host's renewal
  window for at least 10 minutes while some usage read still reaches
  Anthropic. The seat serves until its token runs out, at most 4 hours, and
  the card counts the conversations that would move then.
- **login ends soon**: a login the plugin saw made is about 27 days old.
  Logins last about 30 days by observation; Anthropic publishes no figure.

When no usage read reaches Anthropic, as during a VPN or network outage, an
overdue renewal is no login's fault: the banner says so in one line instead of
a card, with the first seat that stops if the outage lasts, and nothing needs
a new login.

Each card's **Log in** button opens Claude's sign-in in a new tab through the
host's own OAuth routes. Sign in with the seat's own account and choose the
seat's team when Claude asks for an organization: the login replaces the
seat's file and keeps its priority and note. Another team's login replaces
that team's seat or adds a new one, and a login under another account of the
same team renews that account's seat or adds a seat of its own; the card says
which happened. From a browser on another machine, where Claude's redirect to
the host's `localhost` callback cannot load, paste the address the tab lands
on into the card.
`cliproxyapi -config <the host's config> -claude-login` on the host does the
same as the button.

The plugin knows a login was made when the device id the host keeps in the
seat's file changes: the host gives every login a new one and keeps it through
renewals. A file from a login before host 7.2.116 holds no device id until the
host's next request with it adds one, and until then the plugin falls back on
timing: a login is a change to the file that a scheduled renewal cannot
explain, well before the renewal is due or after renewals had been failing.
There a login close to its renewal looks like a renewal, so the card reports
the sign-in without a date and gets no **login ends soon** card, and a renewal
the host forces early looks like a login. A device id that changed while the
plugin was not running marks a login it cannot date, and a dated login still
renewing past its expected end drops the date. On host 8.0+, should a seat
renew after the host refused its refresh token without its device id
changing, the host log gets a warning: the host may have stopped giving each
login a new device id, and the plugin then misses logins.

The page names a window by its length and the requests it gates. `5h Standard`
and `7d Standard` are the 5-hour and all-models weekly windows, which apply to
every request on a seat that has them; `7d Fable` is a model family's weekly
window, which applies to that family's requests on top. Each family is ranked
apart: `Standard` ranks seats for models without a window of their own.

The page, at `/v0/resource/plugins/claude-seat-pacer/index.html`, carries no
data. It asks once per browser tab for the management key and reads from the
plugin's management routes, which the host answers only with that key and,
unless `management.allow-remote` (`remote-management.allow-remote` before 8.0)
is on, only from the same machine.

The routes under `/v0/management/plugins/claude-seat-pacer/` are `GET status`
(the full status as JSON, `?model=<id>`), `GET page-status` (the page's view,
while `web.enabled` is on; `preview=<pace block as JSON>` scores it against
draft pace settings, which nothing routes by), `POST page-boost?seat=<published id>&span=` (the
boost menu's route, with `span` one of `1h`, `4h`, `reset`, `cleared` or `off`,
while `web.enabled` is on), `POST page-reset?seat=<published id>&grant=<grant
id>&request=<request id>` (the reset dialog's route, which uses one of the
grant's resets and answers the reset endpoint's answer, where the same
request id gets the same answer, so a retry uses at most one reset, or, with
`?seat=<published id>&check=1`, reads the seat again, at most once every 15
seconds, while `web.enabled` is on), `POST refresh`, `POST unbind?auth_id=` and
`POST bindings/sweep`.

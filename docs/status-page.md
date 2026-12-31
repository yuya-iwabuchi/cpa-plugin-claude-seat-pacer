# Status page

The plugin adds a "Claude Seat Pacer" entry to the Management Center: a live
dashboard of what the plugin decides and the numbers behind it, and the place
to boost a seat or set its ceiling, tune the plan, use a limit reset or log a
seat back in.

The page asks once per browser tab for the management key. It carries no data
of its own; see [Access and routes](#access-and-routes).

## Words the page uses

- **Windows** are named by length and by the requests they gate. `5h
  Standard` and `7d Standard` are the 5-hour and all-models weekly windows,
  which apply to every request on a seat that has them. `7d Fable` is a model
  family's weekly window, which applies to that family's requests on top.
- **Families** are ranked apart: `Standard` ranks seats for models without a
  weekly window of their own, and each family with one gets its own ranking.
- **Target** is a seat's plan: how much of a window it should have used by
  now. [How it picks](how-it-picks.md#the-plan) explains it.
- **Cost** is the weighted gap to target, negative while a seat is behind.
  The lowest cost among the eligible seats takes the next new conversation,
  after any boosted seat and any seat with no weekly cap on the model.

## The top bar

**Next pick** names the seat that takes the next new conversation, for
Standard requests and for each family with a window of its own. A coloured
dot appears beside each seat name. Families that share a seat share one
entry, such as "Standard + Fable". When every family goes to the same seat,
only the seat name and dot appear.

When a family has no eligible seat, "no seat eligible" appears in red,
followed by a countdown to the first seat back. The wording tells you
what holds that seat:

- "resets in 8m" means its usage window resets in 8 minutes.
- "lifts in 8m" means a ceiling or pause you set lifts in 8 minutes.
- "back in 8m" means the host releases its hold in 8 minutes.

When no family has an eligible seat, the Next pick label disappears and
the bar names the first seat back, for example, "no seat eligible · Seat B
resets in 8m". When only one family has no eligible seat, its entry shows
when the first seat is back and, if there's room, the seat's name.
If every seat's login has expired, the bar says so, since no reset brings
a seat back. While the plugin is off, it reads "plugin disabled · host
routes every request".

A hidden seat still takes conversations. The tiers, ranks, Next pick and
the countdown to the next seat all include it. Visible seats keep the
ranks the plugin gives them. When a hidden seat is first, Next pick names
it and marks it "hidden".

When every seat on a priority tier is paused or at its ceiling, the next tier
down takes over, and Next pick and the ranks move to its seats.

When every seat on every tier is paused or at its ceiling, Current window
shows that requests need another credential.

If a save fails after the seat menu closes, the reason appears beside the
Live button for 20 seconds or until you save the seat again.

At the right of the bar:

- **Live** opens a menu with the page's update status, the age of the
  latest usage reading and the time until the next full check. The page
  asks the plugin for new figures about every 3 seconds while its tab is
  visible. These requests never reach Anthropic. A seat in use updates
  after each reply it serves. The plugin also checks every seat with
  Anthropic at the interval set by `poll-interval` (2 minutes by default).

  The button reads "Paused" when you pause the page, "Slow" when the page
  waits over 5 seconds for an update and "Failed" when the last refresh
  fails. It reads "Stale" when no seat has had a reading for two poll
  intervals, "No readings" when seats exist but none has a reading yet,
  and "Key required" while the page waits for the management key. When the
  page is otherwise live and the warnings box at the top scrolls out of
  view, the button reads, for example, "2 warnings".

  The menu has these controls:

  - **View warnings** returns you to the warnings box. It appears only while
    the box is out of view.
  - **Sync all seats** checks every seat with Anthropic at once, at most
    once every 10 seconds. The next scheduled check is timed from this
    sync. The button reads "Syncing…" during the check, then counts down
    until you can sync again, for example "Sync in 8s".
  - **Pause page** stops the page from refreshing. Seats still serve
    requests and the plugin still tracks usage. **Resume page** starts
    refreshing again.

- The theme switch cycles auto, light and dark. `?theme=dark` on the page's
  address pins one, for a screenshot or a link.

## Seats

Each seat's windows as bars, the weekly ones against their target, with the
gap to target and the time to reset, beside a two-week timeline of each
window's current cycle.

The Seats timeline switches to its phone layout below 600 px wide (about
674 px of browser width). On phones 320 px wide and up, the usage, gap
and reset time columns fit on screen under shared headings at the top:
"used", "gap" and "resets in". The reset column shows just the time,
such as "4d 11h".

The meter grows to fill the remaining space up to a limit. It disappears
on screens about 350 px wide or less, or about 370 px wide or less when a
row shows a reset icon.

A held seat's note wraps below its name to show in full what the seat
takes and when it's back. Chips beside the name show what holds the seat.
A seat's chips that don't fit fold into `+N`, whose tooltip lists them.

A tier heading's chip shortens to "serving" when it doesn't fit. Its
tooltip names the families.

Swipe left to see the timeline. A shaded edge shows there's more to see,
except on the narrowest screens, where the columns reach the card's edge.
On those screens, the reset icons may be a short swipe away. Tapping the
reset time still opens the reset dialog.

- The tick on a `5h Standard` bar marks the [5h
  line](how-it-picks.md#the-5-hour-line), unless the line is turned off. The
  bar turns orange over the line, and the number beside it shows how many
  points over the seat is. The tooltip shows when it will be back under if it
  stays idle.
- Where a window's target has passed 100%, it lies past the end of the bar
  and shows as a chevron at its end ("target past full").
- A window holding its seat off, full or refused, is hatched red and marked
  with a pause; that seat's other windows turn grey. A window at the seat's
  [ceiling](#ceiling-pause-and-boost), short of full or refused, is purple
  and marked with a pause. If a window has a ceiling level, a purple tick
  marks it on the bar regardless of what holds the window. The tick also
  appears on the meter, which may be hidden on a phone. The window's tooltip
  names the level and says when the window is at it.
- A seat eligible for no family is tinted whole, with "takes no new
  conversations", or "takes no requests" while your pause or ceiling holds
  it off every family until it is back, and when it is back, in the words of
  whatever holds it longest: a provider's window "resets in", a ceiling or a
  pause "lifts in", the host's hold is "back in". The tint is red when Anthropic or the host
  holds it, purple when its ceiling does and slate when its pause does. "no return time
  known" stands where nothing says, "until you end it" for a pause with no
  end, after how long it has held ("on for 2d"), and "until you log in"
  where a sign-in is due ("until you log in and end the pause" on a paused
  seat). Amber, with "not read yet" or the age of the reading it is stuck on,
  then "goes after every free seat on its priority tier", when the plugin cannot
  score it;
  "held at its ceiling" replaces that when a window of that reading
  stands at the seat's ceiling, since the scheduler then leaves the seat
  out, and "held at its ceiling for Fable requests", naming the families,
  when the ceiling holds it off only some.
- A window with no reset shows "no open window" in place of the reset
  time. On a phone, it shows a dash there and the full message in the
  window's tooltip.
- A seat still eligible for some family keeps its plain row.

The section's subtitle counts the limit resets you have left. A numbered disc
beside a window is the seat's turn for the next new conversation, 1 first: the
one beside `7d Fable` is for Fable requests, the one beside `7d Standard` for
the rest. While no seat can take a Standard request, the scheduler can still
send a new conversation to a seat the host offers, preferring one Anthropic
has not refused or reported full.

### Priority tiers

When seats have different `priority` values, the page groups them by tier. It
marks the tier taking requests as **serving** and ranks only its seats. Lower
tiers are marked **fallback**. For each skipped tier, the page shows why its
seats cannot take requests: disabled or held by the host, paused, refused by
the provider, full, at their ceiling, or not scored. A full or refused tier
shows as skipped at once, though the plugin still tries it until CLIProxyAPI
stops offering its seats.

The serving tier's heading counts its free seats: those that aren't full,
refused, paused, at their ceiling or stopped by the host, and have a recent
reading. When none is free, a conversation still goes to one of them, unless
you hold them all.

A seat the host has disabled ("host disabled"), or holds in a cooldown that
covers every model ("held by host", with the time it comes back), ranks below
the eligible seats. A seat whose served models the host cools one by one
keeps its rank, since the host still offers it for other models; its tooltip
names the host status.

### Seat chips

The chips beside a seat's name each state one present fact about whether, and
in what order, the seat takes a new conversation. They come in a fixed order:

1. **Standing:** `fallback` on a fallback tier, then any rank that has no
   lane of its own on the seat (see below), named by its family where the
   seats are ranked in more than one: `Fable #2`.
2. **Holds**, each led by how it ends: `‖` lifts on its own or is your
   pause, `✕` waits on someone else. A window that holds the seat names itself: `‖ 7d Standard full`,
   `‖ 7d Fable refused`, `‖ 5h Standard at ceiling`. Its name says which
   requests it holds, so a hold on the Fable window alone keeps the seat's
   Standard rank on its lane. Other holds name their cause: `‖ paused`, whatever
   the pause's end, which comes first, then
   `‖ held by host`, `✕ host disabled`, `✕ login expired`, `✕ not read yet`.
   A pause that has ended since the page last fetched the scores reads
   `pause ended`, outlined, until the next refresh.
3. **Settings:** `ceiling set` while a ceiling is set and no window stands at
   it, which becomes the window's hold chip once one does, and `boosted`,
   or `boosted for Fable` for a boost on one family's requests. A ceiling
   reached only on a window that is already full or refused reads `ceiling reached`, since the seat's conversations move
   all the same. A hold whose level has ended, or whose window has reset,
   since the page last fetched the scores reads `ceiling lifted`, outlined:
   the plugin has released the seat, and the page ranks it at its next
   refresh.
4. **Notices:** `! login failing`, and `login ends ~Dec 7` for a login near
   the end of its life.

A chip's colour says who it is about: red the provider or the host, purple
the operator's ceiling, slate the operator's pause, blue a boost, orange a login to renew. A
filled chip is in effect now; an outlined one is set or coming, and a boost is outlined,
with the reason in its tooltip, while it has no effect: on a paused seat, on
a seat that takes nothing, or on a seat off the serving tier.
The countdown appears beside the timeline, or below the seat's name on
a phone. No chip counts down.
Every chip but a rank or `fallback` has a tooltip with the levels, ends and
families behind it. Chips that would leave the seat's name too little room
fold into one `+N` chip whose tooltip names them.

A seat's rank in each family sits in a numbered disc left of that family's
lane: the Standard rank on `7d Standard` (on `5h Standard` where the seat
reads no 7-day window), and a family's rank on its own weekly lane, such as
`7d Fable`. The disc is filled blue on the seat that takes that family's next
new conversation, and outlined on the rest. A family the seat can't serve
has no disc, since its hold chip says why.

### Ceiling, pause and boost

The sliders at the end of each seat's header, beside the hide control, open
the seat's menu; its ceiling, pause and boost chips open it too. Point at a
row to show the sliders; on a touch screen they always show.

**Ceiling** lists the seat's windows, each with a level box: a whole percent
from 1 to 99, or empty for Off. The arrow keys step it by one and Enter
saves; a level out of range holds Save until you fix it. A window with a
level gets a row of spans under it, after "lasts":

- **1h** and **4h**,
- **Next reset**, until that window's next reset, or an earlier one such as
  a limit reset someone uses (greyed out where its reading names none),
- **Until off**, which lasts until you clear the level.

Beside each window's name are its latest reading, the level saved now while you
have typed another, and when its level ends, or the end a span you picked would
give. A choice you have made but not saved is filled: a level box you have
typed in, and the span you pick, while the span saved now keeps a dashed
outline until you save. Picking a timed span that is already in force starts it
over from now. Saving a level at or below the window's reading stops the seat
at once for the requests that window covers. A window with a level or an
unsaved choice stays in the menu when a reading leaves it out, marked "not in
the latest reading", and a reset span whose reset has passed, moved by more
than a minute since you picked it, or is under a minute away, holds Save until
you pick a span again, as does a new level on a window whose timed level ended
while the menu was open, which would otherwise save with no end. The reset span is off within a
minute of the window's reset.

**Pause** stops the plugin using the seat, whatever its windows read: for 1
hour, 4 hours, until its next reset (**Next reset**: the window an all-models
boost's reset span follows, named in its tooltip), or until you end it (**Until
off**). **Off** ends a live pause. A reset span whose reset has moved by more
than a minute since you picked it, or is under a minute away, holds Save, and
the plugin refuses a pause whose reset moved that far between the reading and
the write.

When a pause, or a level already reached, takes the seat's requests and no
other seat is free, a warning shows before you save, under **Pause** or the
ceilings: "No other seat is free. Requests may fail." When that is so for only
some model families, the warning names them. A seat that is full or refused,
or whose login has expired, is not free. Changing the span of a live pause
shows no warning.

**Boost** sends new conversations to the seat first, for every model or for
one model family's requests alone, picked on the **for** row above the
spans: **All models**, or a family the seats read a weekly cap for, such as
**Fable only**; picking another family restarts the boost from now, and
picking the live boost's own family again keeps it as it is. It lasts
1 hour, 4 hours, until its next reset (**Next reset**: the reset of its
weekly window, the family's own on a boost for one family when the reading
names it, or of its 5-hour window on a seat whose weekly windows name no reset; greyed out,
with the reason, when neither does), or until you end it (**Until off**). **Off** ends a live boost.
A boost for one family counts as boosted only in that family's view. While
no seat reads that family's cap, its requests rank with Standard, and the
Standard ranking shows the boost only while it scores for a model of that
family.
The reset changes that hold Save for a pause hold it for a boost too.

The pause and the boost each show, at the right of their title line, when
the span in force ends, or the end the span you picked would give.

**Save** applies each change in turn: setting a pause first, then ending a
boost, then levels that set or tighten, then levels that rise, then levels
that clear, then setting a boost, then ending a pause, so the seat is not
released between two writes, nor released while still boosted. When one
fails, the menu stays open and says which changes the seat took and which it
did not, and the next Save sends only the rest. A change that gets no reply
may still have landed, so the menu waits for the next reading and says
whether the seat took it, rather than offer a Save that would start a timed
span over. Each level carries the end the menu shows it will have, and the
plugin refuses one that would end elsewhere, as when its timed level ended
or its window's reset moved between the reading and the write. Each Off
carries the end of the setting the menu shows, and the plugin refuses it
when that setting has changed since the reading, as when another tab renewed
it, so a menu left open never ends a setting you have not seen. A seat
hidden on the page counts its boost and its pause in the "hidden" line. When
space is tight, the line shows only the hidden total and Show. Its tooltip
lists each hidden seat and its settings.

While a save is in progress, the seat menu's **Save** button shows a
spinner and "Saving…". Saves on different seats run at once. If you open
the menu for a seat that's still saving, the menu waits for that save.
The page shows a change as soon as the plugin answers it, without waiting
for the next read. If a save fails after the menu closes, the reason
appears beside the Live button in the top bar for 20 seconds or until you
save that seat again. If the bar is narrow, the reason appears just below
it. A tooltip shows the full text if the bar cuts it short.
[How it picks](how-it-picks.md#boosts) says what a boost does,
[Ceilings](how-it-picks.md#ceilings) what a ceiling does, and
[Pauses](how-it-picks.md#pauses) what a pause does.

### Limit resets

Anthropic grants some accounts limit resets, which empty a window by hand. A
seat holding any shows a reset icon after the time to reset of the window
each kind is for: a full reset on `7d Standard`, a family's reset on that
family's cap, or, on a seat without that window, the first window the reset
empties. The section's subtitle counts the pool's resets left by kind.

Pointing at the icon lists each kind with how many are left and when they
expire, and each window one would empty, reading now and after; the bars
mark what it gives back. A reset keeps each window's reset time, so what it
gives back has to be spent before that window resets.

<img src="limit-reset.png" width="380" alt="The Use a reset dialog for one seat: one full reset that expires Dec 4, and the three windows it empties with their reading now, 0% after, and the time each has left; a note that a reset can't be undone; buttons to open Usage on claude.ai, cancel, or use one full reset.">

Clicking the time to reset opens **Use a reset**, which lists the same windows
with the time each has left and uses one reset of the kind you pick once you
confirm. A reset cannot be undone, and the plugin uses one only when you
confirm it.

- After the claim, the dialog reads the seat again up to four times over about
  two minutes. A read the plugin skips, because a poll or another check is
  reading or the seat was read within the last 15 seconds, goes again 15
  seconds later without counting, which can stretch the wait by up to a
  minute. It closes once the seat's usage shows the reset and the host
  offers the seat again; otherwise it stays open and says which of the two is
  still missing. **Continue in background** closes it at once and leaves the
  checks running while the page stays open.
- A check that finds the seat held by a cooldown the reset ended asks the host
  to clear it, as a poll does. A host before 8.0.12 cannot, and keeps the seat
  until the cooldown ends, which the page warns about.
- A claim whose answer never reached the page is remembered in that browser
  for 15 minutes, or until the seat's reading shows the reset used. Using that
  kind of reset on the seat again in that time resends the same claim, which
  the endpoint answers as it did the first, so the two use at most one reset.
- A Fable reset also gives back Fable's part of `7d Standard`, which the usage
  endpoint does not report. Fable is capped at half the weekly limit, so the
  page estimates that part as half the Fable cap's reading and marks it as an
  estimate.
- **Open Usage on claude.ai** links to the same resets on claude.ai. That link
  cannot pick the seat's team, so switch to it there.

## Current window

Each seat's use of its current window against the target curve, one window at
a time: `7d Standard`, each family's weekly cap the cost weighs, and `5h
Standard`. The line above the chart spells out the cost formula for the
window shown.

- A weekly view lists the seats in their ranking order, each with where it is
  headed at its last 24 hours' rate. While a boosted seat or one with no
  weekly cap is eligible on the serving tier, the list splits under
  **boosted**, **no weekly cap**, **weekly cap** and **held off**.
- When a seat is over its [5h line](how-it-picks.md#the-5-hour-line), its
  cost adds up under its bar as "−18.6 week +19.0 over 5h". For Fable
  requests, "−18.6 week −14.3 Fable +19.0 over 5h" includes half the 7d
  Fable gap. If the line changes the seat's rank, a second line shows where
  it would rank without it, for example "#2 without the 5h line".
- The 5-hour view shows how close each seat is to filling its window. The
  tinted row marks the seat that takes the next new conversation. "full in
  ~1h 14m" assumes the last hour's rate continues. With the 5h line on, the
  chart draws the line and a tick marks it on each seat's meter. Seats over
  the line show how many points over they are. For a seat with no weekly
  cap, the dashed line shows the weekly plan squeezed into five hours.
  **Tune the plan** is hidden when the chart shows only the 5h line because
  the weekly plan does not affect that line. A seat whose latest usage read
  reports no 5-hour window appears last in its tier, marked "no 5h Standard
  limit".
- Above 100% the plot is shaded and ruled "past full". The curve's label
  names the day it reaches 100% and, on a plan that keeps rising, where it
  lands at the reset.
- A stretch in which Anthropic refused the seat, or a window bearing on the
  line read full, is a hatched sleeve around the seat's line. A seat held now
  has a pause in place of its dot, and one the host has disabled a cross.
- A boost is marked ⤒ in the seat's colour where it began, and the line glows
  along its top for as long as the boost lasted. The glyph's tooltip gives the
  boost's span and, for an ended one, how long it lasted and whether it ran
  out, was cleared or was replaced.

**How to read this chart**, under the plot, explains how the next pick is
chosen, what takes a seat out, the target line, the forecast and the marks.

### Tune the plan

<img src="tune-the-plan.png" width="900" alt="The Current window chart with the Tune the plan fold open: the running plan as a solid line and a back-loaded draft as a dashed curve through four points, the draft described in words above the running plan, the Preset, Full by and After 100% controls, the Points list with each point's day, percent and stretch kind, and a preview line naming the next Standard pick under the draft.">

The **Tune the plan** fold edits the plan as a points curve and says it in
words, with the running plan beside the draft. A plan set by `shape` and its
knobs shows as points, and turns into `shape: points` at the first change.

- **Preset** (Even, Back-loaded, Front-loaded, S-curve), **Full by** (the day
  the plan reaches 100%, from 3.5 to 7) and **After 100%** (Keep rising or
  Hold) set the points from two knobs. Past that, the curve is yours.
- While the fold is open, on a weekly chart, drag a point, double-click to
  add one, and select one to
  move it with the arrow keys or remove it with Delete. A selected point shows
  a diamond for the stretch into it: drag the diamond and the stretch bends
  toward it; the scroll wheel over it, or + and −, sets how hard it pulls.
- **Points** sets each point's day and percent exactly and how the curve runs
  into it: smooth, straight, step or guided. **+ Add** adds a point, and × on
  a row removes it.
- **Undo** and **Redo** (⌘Z and ⇧⌘Z, or Ctrl+Z and Ctrl+Y) step back to the
  last saved plan. **Defaults** drafts the plan the plugin runs with no pace
  settings, and **Discard** drops the draft.

The draft is drawn dashed on the weekly chart, and the serving seats are
ranked by it against their current readings, with the next Standard pick
named and each move from the running order marked. **Save** writes only the
changed settings to the host's config file through the host's own config
route: into the block's nested `pace:` mapping where it has one, removing any
dotted twin of a changed key, and otherwise as top-level dotted keys, as the
Management Center writes them. The plugin applies them within seconds, and no
conversation moves.

## Over time

<img src="over-time-stacked.png" width="900" alt="The Over time chart in its Stacked form over two weeks of 7d Standard: three seats' use piled into the pool's total under the 300% line of what the pool holds, a bracket over each day with the pool's use and this host's part of it, each band hatched where its seat was full, reset marks where a seat's band falls, and past now each band held until its seat's reset; beside it, what the pool has left now and, day by day, when each seat resets and what it brings back.">

One window across the recorded cycles, counting every seat in the pool
whatever its tier. Pick the window, the form and the span along the top:
1d to 30d or All on a weekly window, 6h to 7d or All on `5h Standard`. Drag
the plot, or the window on the navigator strip under it, to pan; pinch, or
scroll with Ctrl or ⌘ held, to zoom. **Back to now** returns.

- **Stacked**, the default, piles the seats' use into the pool's total
  against what the pool holds: one full window per seat able to spend it. It
  strikes through each seat's full or refused stretches, and runs past now to
  show what comes back at each reset if no more is used. The side list stays
  at now whatever span the chart shows.
- **Lines** draws each seat's use, with refusals sleeved and boosts marked as
  on Current window. The side list follows the span in view as you pan or
  zoom.

<img src="over-time-lines.png" width="900" alt="The same chart in its Lines form: each seat's use of 7d Standard against its target over two weeks, with day brackets above and a side list giving the use in view, and this host's part of it, for all seats and for each seat, then what the pool has left now and the next reset.">

In **Stacked**, the side list opens with what the pool has left now and what a
full pool holds ("328% of 1000% left now"). Below it, each local day's heading
gives the total that comes back at resets if no more is used. The first reads
"Resets today", "Resets tomorrow" or "Resets" followed by a date. Later
headings give just the day and the total. Each seat's line gives the time of
its reset and what it brings back. On a day with one seat, the amount appears
only in the heading.

On other views, such as 7d Fable, a seat full or refused on 7d Standard is
out of the pool's total and appears in the list at the time it rejoins. A
red line names the seat or gives the count if several seats are out.

In **Lines**, the first line gives the use in view for all seats, with one
line per seat below it. Use adds up across resets, so a seat can show more
than 100%. The second-to-last line gives what the pool has left now. The last
line shows the next reset with a dot in the seat's colour, the amount it
brings back and its day and time.

Point to a line, tap it or give it keyboard focus to see its tooltip. Where
the window has room, tooltips open to the left so the list stays readable.
A seat name too long for its column is cut before its last part where that
part is short, so you can tell apart seats whose names differ only at the
end. The tooltip gives the full name.

- In **Stacked**, a seat's tooltip gives the date of its reset and how long
  until then. The top line's tooltip gives how much is used now and this
  host's share of it.
- In **Lines**, a seat's tooltip gives its resets in view, what went unused
  at those resets and how long the seat was full or refused. The tooltip for
  all seats gives weekly use alongside the pool's size ("14.7 seats' worth
  a week, from 10 seats") and how long every seat was full or refused at
  once. For spans under a day or on 5h Standard, it gives use as a percentage
  of what the seats renewed in view instead of the weekly figure. The tooltip
  on either of the last two lines lists every reset ahead.

Both shade the stretches in which every seat was full or refused at once, and
mark each reset with ↻. On a weekly window, brackets over the plot give the
pool's use per local day, or per week from Monday once days are too narrow;
each bracket's tooltip sets that against what the pool renews and splits it
by seat. With every seat on the same plan, these figures show whether the
pool has enough seats, though use understates demand while every seat is
full or refused.

### This host's share

Every page shows Anthropic's per-seat totals, which cover all hosts and
direct Claude sign-ins.

On a weekly window, the figures over each day or week are the total use and,
under it, this host's estimated share, marked "≈ this host". A day or week
cut by the edge of the view shows its figures in its tooltip only. The rest
of the total comes from another host or a direct sign-in. Requests this host
serves while the plugin is off, or that it served before a restart with
`persist-history` off, count as elsewhere. The tooltip splits the share by
seat. In **Lines**, the side list gives this host's share of each seat's use
in view where it can be estimated.

The plugin multiplies each request's list price by the share of the window a
dollar uses. It learns that rate for each day from the seat-days within three
days of it that used the least per dollar, since use from elsewhere only
raises it. A changed limit shows within a few days.

The estimate runs high for a seat with a larger quota than the others,
because the plugin takes every seat to hold the same quota, and when other
hosts use nearly every seat every day.

The figures need at least three seat-days that each used 5% of the window,
and start with the first whole day on record. In **Stacked**, the figure in
the top line's tooltip starts a week after the record does. In **Lines**, if
the span in view starts before this host's record, a note gives the date
this host is counted from.

Each section drops its `5h Standard` view while a seat it draws has a latest
usage read reporting no 5-hour window and none of them has one. Over time
draws no seat the host has disabled, so it can drop the view while Current
window keeps it. Its `5h Standard` view leaves out a seat whose latest usage
read reports no 5-hour window, whatever it recorded before, and names it
under the list.

## Bindings and the routing log

**Bindings** lists the conversations bound to each seat: session, provider,
model, seat, when it was bound, when it was last seen and how many times its
binding has been looked up (Hits), sortable by any column. It shows up to 200
rows, drawn from the 500 conversations seen last, and names the full count. A
row says "moves on next request" when its seat is paused or at its ceiling, or
when a seat on a higher tier is free again.

**Routing log** lists the recent decisions, newest first. The four outcomes are
**new pick**, **kept seat**, **moved** and **declined**. Open a new pick or
move to see the costs for seats on the serving tier and any held seat above
it. When a subagent ranks like a new conversation because its parent's seat
is over the 5h line, a note names that seat and says how many points over
the line it was. The note appears even when the parent's seat wins.

## Warnings and logins

A warning banner names anything that leaves the plugin inert or degraded, such
as a seat not read yet, a failing usage poll, a setting out of bounds, a seat
the host keeps cooled after its quota came back, or boosts, pauses and
ceilings not saved to disk or not read from it.
[Troubleshooting](troubleshooting.md) covers each.

<img src="login-cards.png" width="900" alt="The warnings banner with four login cards: two seats whose login expired and whose conversations moved, one whose renewal is failing and stops serving at 4:30 PM, and one whose login is 28 days old, each with a Log in button.">

The banner leads with a card for each seat whose Claude login needs you:

- **login expired**: the host can no longer renew the seat's token, or
  Anthropic revoked it, so the seat serves nothing and its conversations have
  moved.
- **login failing**: the seat's token has stayed inside the host's renewal
  window for at least 10 minutes while usage reads still reach Anthropic. The
  seat serves until its token runs out, at most 4 hours, and the card counts
  the conversations that would move then.
- **login ends soon**: a login the plugin saw made is about 27 days old.
  Logins last about 30 days by observation; Anthropic publishes no figure.

When no usage read reaches Anthropic, as during a VPN or network outage, an
overdue renewal is no login's fault. The banner then says "Login renewals
overdue since …" in one line instead of cards, with when the first seat stops
if the outage lasts.

**Log in** opens Claude's sign-in in a new tab through the host's own OAuth
routes. Sign in with the seat's own account and choose the seat's team when
Claude asks for an organization: the login replaces the seat's file and keeps
its priority and note. Another team's login replaces that team's seat or adds
a new one, and a login under another account of the same team renews that
account's seat or adds a seat of its own; the card says which happened. From
a browser on another machine, where Claude's redirect to the host's
`localhost` callback cannot load, paste the address the tab lands on into the
card. `cliproxyapi -config <the host's config> -claude-login` on the host does
the same as the button.

### How the plugin dates a login

The host keeps no login time, so the plugin infers one. Every login gives the
seat's file a new device id, which renewals keep, so a changed device id is a
login, dated by the file's `last_refresh`.

A file from a login before host 7.2.116 holds no device id until the host's
next request with it adds one. Until then the plugin falls back on timing: a
change to the file that a scheduled renewal cannot explain is a login. That
takes a renewal the host forces early for a login, and misses a login close
to a renewal, which then gets no date and no **login ends soon** card. A
device id that changed while the plugin was not running marks a login it
cannot date, and a dated login still renewing past its expected end drops the
date. On host 8.0+, a seat that renews after the host refused its refresh
token, with no new device id, logs a warning in the host log: the host may
have stopped giving each login a new device id.

## Hiding seats

The eye beside a seat's name hides it from every view, bindings and routing
log included, in that browser only; routing is unchanged. A seat the host has
disabled is hidden the same way and returns once the host enables it. `N
hidden · show` under the seats, or `N hidden (k host disabled) · show`, draws
every seat again, the disabled ones only until the page reloads and never in
Over time.

## Access and routes

The page lives at `/v0/resource/plugins/claude-seat-pacer/index.html` and
carries no data. It reads the plugin's management routes, which the host
answers only with the management key and, unless `management.allow-remote`
(`remote-management.allow-remote` before 8.0) is on, only from the same
machine. After five failed key checks the host locks the address out for 30
minutes, so the page stops at the first refusal.

The routes sit under `/v0/management/plugins/claude-seat-pacer/`:

| Route | What it does |
|---|---|
| `GET status?model=<id>` | The full, unmasked status as JSON. |
| `GET page-status` | The page's masked view, while `web.enabled` is on. `model=<id>` scores for a model, `family=<id>` (repeatable) adds the scores for another model, `sync=1` reads every seat first, and `preview=<pace block as JSON>` scores against draft pace settings, which nothing routes by. `have_history=<seat>.<tag>,…`, and `decisions_after=<instant>` with `decisions_held=<count>`, the number of its entries at that instant, name what the page already holds, which the answer then leaves out. |
| `POST page-boost?seat=<id>&span=<span>&family=<family>&until=<end>` | Sets or clears a boost; `span` is `1h`, `4h`, `reset`, `cleared` or `off`; `family`, with a span only, is a model family (`Opus`, `Sonnet`, `Fable` or `Haiku`, in any case) to boost the seat for that family's requests alone, absent or empty for every model, and any other value, or a non-empty `family` with `off`, is refused with 400; `until`, with `off` only, is the end the caller expects the boost in force to have (an RFC 3339 instant, or `none`), and a boost that ends elsewhere, by more than a minute, is refused with 409 and stays. |
| `POST page-pause?seat=<id>&span=<span>&until=<end>` | Sets or clears a pause; `span` is `1h`, `4h`, `reset`, `cleared` or `off`; `until` is the end the caller expects (an RFC 3339 instant, or `none`): with a span, the pause's, and one that would end elsewhere, by more than a minute, is refused with 409 and changes nothing; with `off`, the pause in force, and one that ends elsewhere is refused with 409 and stays. |
| `POST page-ceiling?seat=<id>&window=<window>&level=<level>&span=<span>&until=<end>` | Sets or clears the ceiling's level on one window: `window` is `five_hour`, `seven_day` or `weekly_scoped:<family>` (`Opus`, `Sonnet`, `Fable` or `Haiku`); `level` is a whole percent from `1` to `99`, or `off`; `span`, with a level only, is `1h`, `4h`, `reset` (that window's own reset) or `cleared` (no end), and left out keeps the window's current end; `until` is the end the caller expects (an RFC 3339 instant, or `none`): with a level, the level's, and one that would end elsewhere, by more than a minute, is refused with 409 and changes nothing; with `off`, the level in force, and one that ends elsewhere is refused with 409 and stays. |
| `POST page-reset?seat=<id>&grant=<grant id>&request=<request id>` | Uses one of the grant's resets and returns the endpoint's answer; the same request id gets the same answer, so a retry uses at most one reset. |
| `POST page-reset?seat=<id>&check=1` | Reads the seat again, at most once every 15 seconds. |
| `POST refresh` | Reads every seat now. |
| `POST unbind?auth_id=<credential id>` | Drops every binding on a seat. |
| `POST bindings/sweep` | Drops the bindings idle past `affinity.ttl`. |

The `page-*` routes take the page's published seat ids and answer only while
`web.enabled` is on. The page's **Save** goes through the host's own
`plugins/claude-seat-pacer/config` route.

# Agent brief

Host line references are to CLIProxyAPI v7.2.149 source (tag `v7.2.149`,
commit `2a6b87ac`) unless they name another version. The host-driven tests
pass against v7.3.7, v7.3.10, v7.3.15, v8.0.4, v8.0.13, v8.0.15, v8.0.20,
v8.0.35, v8.0.44, v8.1.27, v8.1.36 and v8.1.40. The deployment target is
7.3.7+, the first host to offer a scheduler every priority tier.

## What this plugin is

A CLIProxyAPI plugin that uses up each Claude OAuth subscription seat's weekly
quota before it resets. Every new conversation goes to the seat furthest
behind a plan that spends its quota steadily and finishes a little before the
reset, and each conversation stays on one seat so Anthropic prompt caches keep
hitting. A seat with no weekly cap on the requested model, meaning its latest
usage read and the responses since show no weekly window covering that model's
family, has no weekly quota to lose: its 5-hour window is its only quota. It
is paced against that 5-hour window and goes ahead of every seat with a
weekly cap that is not boosted, so a seat with a weekly cap that is not
boosted starts a conversation for that model, other than a subagent of one it
already holds, only while no seat without one is eligible. A seat whose
latest usage read shows weekly windows and no 5-hour window, as a plan with
no 5-hour limit reports, is paced and gated by its weekly windows alone.

`pace.session-weight`, 1 by default and 0 for off, is the 5h line
(`pace.SessionLine`): on a seat with a weekly cap, each point of 5-hour use
over a line rising from 10% to 90% of the window costs that many points of the
seat's lead, and use under it earns nothing. It never makes a seat ineligible
and never moves a bound conversation, but while any seat is eligible, a
subagent whose parent's seat is over the line is ranked instead of joining it.
It only takes lead away, so an idle 5-hour window never outranks a weekly gap.

An operator's boost (`internal/runtime/boosts.go`) puts an eligible seat
ahead of every other eligible seat for new conversations, other than a
subagent joining its parent's seat, until it ends; it moves no bound
conversation and never makes an ineligible seat eligible. A boost covers
every model, or one model family's requests alone (`model.Boost.Family`),
and a seat holds one boost at a time.

An operator's ceiling (kept in the same store) is a level on any of a seat's
windows, each lasting its own span, and makes the seat unusable for any
request a window at or above its level bears on: the seat starts no
conversation, its bound conversations move, a subagent does not follow its
parent there, a priority tier held whole gives way to the next one down, and
when every seat offered is held the pick declines with them in
`ExcludeCandidates` rather than choose one. An operator's pause, in the same
store, holds a seat the same way for every request the plugin governs,
whatever its windows read, until it ends.

The preference is a policy, not a bug to fix: `LandingTarget` defaults above
full on purpose, because weekly quota left at reset is lost. 1.0 removes only
the extra lean that plans each seat to finish early; a seat still holding
quota near its reset is behind its plan either way and still goes first. An
even spread is the host's round-robin, with the plugin disabled. Changing that
default changes what the plugin is for.

## The two facts the whole design rests on

**1. A moved conversation loses its prompt cache.** In a long conversation
nearly every input token is a cache read, and a cache read costs a small
fraction of a fresh input token. Anthropic isolates caches between
organizations, so moving a live conversation to a credential in another org
pays full price, plus the cache write, for everything it has already sent.

**2. `request.intercept_before` is where every conversation key is derived.**
`scheduler.pick` receives `Headers` and `Metadata` but **not the request body**.
Claude Code sends its session and agent ids in `X-Claude-Code-*` headers on
model requests, but other clients put the conversation id only in the body, and
the pick cannot tell a client's own copy of a bridge header from the plugin's.
`request.intercept_before` receives the headers and the full body: it derives
the key for every client, from the header rules or from the body, answering
from the headers without decoding the body when they name the conversation
and the host's payload puts `Headers` ahead of `Body`, as it does, and it
clears every bridge header the client sent. Header mutations it returns
survive into `opts.Headers`, which the host clones verbatim into
`SchedulerOptions.Headers`. So the interceptor injects the key as a private
header; the scheduler reads it back.

This header bridge is emergent behaviour, not a documented contract.
`TestHeaderBridgeSurvivesToSchedulerPick` asserts it round-trips through a real
host; it skips without `CPA_SOURCE_DIR`, and `internal/runtime/WIRE.md` carries
the run. Do not remove that test.

## Host invariants that constrain the code

- **`scheduler.pick` has no timeout.** Context cancellation does not unwind the
  plugin, so a blocking call there parks a goroutine permanently and holds
  off the plugin's unload, which waits for every call in flight. The pick
  reads in-memory state only; all fetching happens on a background goroutine.
- **Only a macOS host before 8.0.31 unmaps a plugin library.** Host 8.0.31+
  loads each one from a content-addressed copy and, on unload, only detaches
  it: the image and its globals stay resident until the host restarts, and
  loading the same bytes under the same plugin id again reuses them. Earlier
  Windows hosts never release a loaded DLL on unload either, and Go links a
  Linux library with `-z nodelete`, so `dlclose` leaves it mapped. `Shutdown`
  therefore stops the poll loop and closes the local API socket. A host before
  8.0.31 also frees its callback table once `cliproxy_plugin_shutdown`
  returns, and on macOS unmaps the library, so before it returns `Shutdown`
  waits a bounded time for outstanding host calls; one the host holds past
  the wait can still outlive it.
- **An escaped panic terminates the proxy.** `recover()` does not cross the C
  boundary, and the host's guard runs in its own Go runtime. Every exported
  entry point in `main.go` recovers, `runtime.Plugin.Call` recovers again, and
  every goroutine the plugin starts runs its work under a recover: a host
  callback's panic becomes that call's error, the poll loop runs through
  `guard`, the usage fetch turns one into a failed fetch, and `host.spawn`
  drops whatever else escapes. The local API socket's per-connection goroutines
  belong to net/http, which recovers a handler's panic; its handler makes no
  host callback, and the server stops passing its own log lines to the host
  once it starts closing.
- **Never return an error envelope from `scheduler.pick`.** It hard-fails the
  request with no fallback to another scheduler plugin or the host's
  selector. `Handled: false` is the safe
  decline and the answer to anything the plugin is unsure about;
  `runtime.Degrade` gives each method its least damaging failure.
- **`pick` is called concurrently with no serialization.** Config is held in an
  `atomic.Pointer`; the quota store, binding store, boost store and decision
  log lock internally; everything else mutable sits behind a mutex held only
  for field access and never across a host callback. The locks that
  serialize the poll loop's and the local API socket's start, stop and polls,
  the boost store's `saveMu`, which serializes each boost, pause or ceiling
  change with its file write, and `claimMu`, which runs one limit-reset claim
  at a time, are held across that work, host callbacks and bounded waits
  included; the pick never takes them.
- **Candidates are pre-filtered, and the plugin picks the priority tier.**
  Disabled, cooling, model-incompatible and already-tried credentials are gone
  before the plugin is asked. The plugin registers
  `scheduler_across_priorities`, so the host offers the usable seats of every
  tier. `servingTier` narrows them to the highest `priority` with a seat the
  operator neither paused nor capped, counting another provider's credentials
  as free, and the plugin paces only across that tier. A tier whose seats are
  all refused or full still serves until the host cools them. After a decline
  the host's own selector makes a fresh choice on the highest tier left after
  `ExcludeCandidates`; its session affinity can keep a conversation on a lower
  one. The status view applies the same filter where it can see it:
  `runtime.ApplyHostState` scores a seat the host has disabled, or holds in a
  credential-wide cooldown, as `not-a-candidate`, taking a cooldown to be
  credential-wide when it names no end or ends at the reset of a refusal the
  plugin recorded. Any other unavailable seat keeps its score: the host lists
  a seat unavailable once it cools every model the seat has served, and still
  offers it for other models. A refusal under
  `upstream.claude.model-level-cooling` matches a recorded refusal, so that
  seat is held off every family. In a pool of several tiers the page groups
  seats by tier, and the serving tier's heading says how many seats it is
  paced across.
- **The plugin owns affinity for what it routes.** The host asks the plugin
  before its own selector, and a plugin that answers `Handled: true` skips
  that selector, `SessionAffinitySelector` included, so
  `routing.session-affinity` governs only the requests the plugin declines
  and either value works. A plugin pick never seeds the host's affinity cache
  (`SessionCache.Touch` refuses to create entries), so a hybrid where the host
  keeps affinity and the plugin only biases cold starts cannot bootstrap.
  `host.affinity.lookup` (host 7.2.156+) answers `unsupported` while a plugin
  scheduler is wired, so it tells this plugin nothing.
- **A credential cooldown outlasts an early quota reset.** A 429 refusing the
  5-hour or weekly window cools every model on the seat until the latest reset
  it names, a family cap's included, and the host never re-checks it; with
  `upstream.claude.model-level-cooling` on it cools only the refused model, and
  lists the seat unavailable only once every model it has served is cooled.
  `host.routing.reset_cooldown` (host 8.0.12+) ends the cooldown without
  writing the credential file, and clears the seat's other per-model cooldowns
  with it. The plugin calls it only for a cooldown `findStaleHold` ties to an
  ended 5-hour or weekly refusal whose window has since cleared or rolled, or
  that a usage read no longer reports, at most once per refusal span. Each
  limit reset Anthropic confirms was used through the status page allows one
  more call for that seat. An older host answers `unsupported host callback`,
  and the status page warns instead.
- **The host asks scheduler plugins in order, and a decline falls through.**
  It orders the non-fused scheduler plugins by plugin `priority`, highest
  first, then by id. Host 8.1.1+ (`Host.PickAuth` in
  `internal/pluginhost/scheduler.go`) asks each in turn: a plugin that answers
  `Handled: false`, or one whose `Handled: true` answer is invalid, passes the
  request to the next, minus the `ExcludeCandidates` every earlier decline
  named, and the host's own selector runs only after every one declines. An
  error from any of them ends the pick there. A host before 8.1.1 asks
  only the first one and gives its decline to its own selector. So on 8.1.1+
  this plugin's decline can reach another scheduler plugin before the
  built-in selector, and a scheduler plugin ordered ahead of it can take a
  Claude request, or narrow the candidates, before this plugin sees it.
- **Home mode bypasses the scheduler hook entirely**, while
  `request.intercept_before` still runs. No field the plugin receives names the
  mode, so the status page cannot warn about it; the symptom is a decision log
  that stays empty under live traffic.
- **Declare the schema the host can take** (`DeclaredSchema`): the host
  refuses a plugin whose declared version exceeds its own, so the plugin
  declares 7 to a host that announces 7 or more (8.0.44+) and 1 to any other.
  From 7 the host honors `request_interceptor_omit_body_after` and leaves the
  request body out of `request.intercept_after`, which the plugin answers
  unread. Never declare the `before` counterpart: the conversation key is read
  from that body.
- **Resource routes are served to anyone who can reach the host's port**, with
  no key and no loopback check, so the resource route carries the static page
  and nothing else. The page's data is the `page-status` management route,
  which needs the key and, unless `management.allow-remote`
  (`remote-management.allow-remote` before host 8.0) is set, a loopback
  client. For a plugin declaring a schema below 6 the host HTML-escapes every
  string in a management JSON body, and from 6 it sends the body as is; the
  page restores the text once when the payload's `plugin.schema_version` is
  below 6. The host bans a client address, loopback included, for 30 minutes
  after five failed key checks, a request with no key among them, so the page
  never sends a request without a key and stops at the first refusal.
- **The Log in button drives the host's own Claude sign-in.** The page calls
  `anthropic-auth-url`, `get-auth-status`, `oauth-callback` and
  `oauth-session` under the host's `/v0/management/` with the key it already
  holds, and the plugin proxies none of them. Those routes answer unescaped
  whatever schema the plugin declares, and sign-ins share one callback port.
  The host saves a login under a file name it derives from the account and the
  organization (7.2.158+; the email alone before), replacing that file and
  moving an older-named one to the new name, so a login under another
  account, or onto a renamed file, lands as a seat of its own.
- **A seat's login is read from its file, never from its token.**
  `readLogin` decodes only `expired`, `last_refresh`, `organization_name` and
  `claude_device_ids`, and keeps a digest of the device id, never the id. The
  host keeps no login time, so the plugin dates logins by host behaviour no
  contract states, read from v8.0.41 source:
  - every login writes a new device id (`ExchangeCodeForTokens` in
    `internal/auth/claude/anthropic_auth.go` calls `GenerateDeviceIDPool`,
    7.2.116+), which `MergeExistingAuthMetadata`
    (`sdk/cliproxy/auth/metadata_merge.go`) keeps when the login is saved over
    an existing file;
  - a renewal keeps the id (`Refresh` in
    `internal/runtime/executor/claude_executor_auth.go`);
  - a file with no valid id gets one, without a renewal, on its next request
    (`ensureDeviceIDPoolLocked` in `internal/auth/claude/identity.go`).

  So a new id is a login, dated by a `last_refresh` that moved forward and
  undated otherwise. Without an id on both readings the plugin falls back on
  timing (a renewal well before `model.LoginRefreshLead`, or after renewals
  failed), which takes a forced renewal for a login and misses one close to a
  renewal. A refresh token the host lists refused (8.0+) should renew only
  through a login, so `readLogin` logs a warning when one renews under the
  same id. When that warning appears, or when adding a host version to the
  tested list, re-read the functions above and reconsider the signal.

## Wire format

Plugins are C-ABI shared libraries (`-buildmode=c-shared`) exporting
`cliproxy_plugin_init`, which installs a `{call, free_buffer, shutdown}` vtable.
Every call is a JSON envelope `{ok, result, error}` over that boundary.

Casing is mixed and load-bearing: host-bound callback requests use snake_case,
while payloads modelled on the host's `sdk/pluginapi` structs are untagged Go
structs there and so travel as **PascalCase**. `internal/runtime/wire.go` encodes
which is which. Do not "normalise" the tags.

## Architecture

```
main.go              cgo boundary, panic guard, method dispatch
internal/model       domain types + config; imports nothing else here
internal/httpx       case-insensitive header index; imports nothing else here
internal/quota       usage-endpoint client, response-header parsing, snapshots, utilization history, refusal spans and login instants
internal/pace        the scoring curve and the staleness gates; pure functions over model types
internal/session     conversation identity extraction + binding store
internal/runtime     wire types, hook handlers, plugin lifecycle, decision log, status and warnings, spend ledgers, local API socket
internal/web         embedded status app: page on the resource route, data behind the key, the local API's seats answer
cmd/webdev           fixture server that renders the status app from synthetic seats or a recorded history file
```

`model` and `httpx` are the leaves: every other package imports `model`, and
`quota`, `session` and `runtime` import `httpx`. `pace` and `session` are pure
and unit-testable without the host.

## Rules for changes

- Tests must not reach the network. The usage client sends every request
  through an injected Doer, which tests stub.
- Never log a token, a refresh token, or a request body.
- The usage URL receives every seat's token, so `model.Config.Normalize`
  admits only `https://api.anthropic.com` and loopback `http`.
- The page publishes credential ids, conversation keys and login team ids as
  an HMAC under the install key in `page-id.key`, or a random per-process key
  when that file cannot be used. Never fall back to an unkeyed hash: a
  credential id is routinely an account address and a conversation key can
  digest a prompt, and an unkeyed digest lets a screenshot confirm a guess.
  Emails are masked to their first letter and domain, and an operator's `note`
  appears as written.
- A comment states a present-tense fact the code cannot show. Change history
  and rationale go in the commit or PR.
- Config bounds live in `model.Config.Normalize`: give a new setting its range
  there, not in the code that reads it. A setting clamped to its upper bound,
  or one the operator set that is raised to fit another, returns a warning,
  which the status page shows.
- The Management Center saves each `configFields` entry as a top-level key
  under its dotted name, which `decodeConfig` expands, winning over the nested
  form. A field's `Name` is therefore the dotted YAML path of the key it sets.
  `enabled` has no field: the host renders its own toggle.
- `pluginName` in `main.go`, `NAME` in the Makefile, the history path in
  `internal/runtime/poller.go`, the library name in `.github/workflows/` and
  `.github/scripts/`, and the plugin store registry `id` stay equal: the host
  derives the plugin id from the library filename, and the config block, the
  management routes and the history directory all carry that id.
- `TestPageMath` lifts the functions it names out of `internal/web/index.html`
  by their two-space-indented `function name(` line and the `}` that closes them
  at that indent, and runs them under node with only `H_HOUR`, `H_DAY`,
  `RESET_TOLERANCE_MS` and `num` defined and `poolRenewal` and `refusedSpans`
  stubbed, so each stays a top-level function of that shape that calls only
  the functions the test names.
  `TestPageCurveMatchesTheScorer` lifts the curve functions the same way, with
  only `num` and `clamp` defined, and holds them to `pace.Target`.
  `TestPageSessionLineMatchesTheScorer` lifts `sessionLine`, `onLine`,
  `overLine`, `lineBackText` and `laneState` the same way, with only `H_HOUR`,
  `PACE_BAND`, `lineOn`, `gatedOnly`, `num`, `clamp`, `sessionOnly`,
  `counted` and `durText` defined, and holds them to
  `pace.SessionLine` and `pace.OverSessionLine`.
  `TestPagePlaceWithoutTheLine` lifts `placeOffLine`, `rankAuths`, `isFree` and
  `overLine`, with `num`, `counted` and `seatOrderByID` defined and the score,
  hold and seat lookups stubbed, and holds them to `pace.Rank` with
  `SessionWeight` at zero.
  `TestPageTuneSaveBody` lifts `tuneSaveBody` the same way, with nothing
  defined. `TestPagePointsPlanParses` lifts `pointDay`, `pointPct` and
  `pointsPlan` the same way, with only `CURVE_DAYS` defined, and `sameCurve`
  with nothing defined. `TestPageCeilingMatchesTheRuntime` lifts the page's
  ceiling functions, `ceilReached` and those it calls, with only `STANDARD`,
  `CEIL_FAMILIES`, `nowMs`, `num` and `sortedWindows` defined, and holds them
  to `model.Ceiling.Reached`. `TestPageResetMatchesTheRuntime` lifts
  `parseT` and `seatReset` the same way, with only `H_DAY` defined, and holds
  `seatReset` to `runtime.BoostResetAt`. `TestPageDownNoteNamesTheLongestHold`
  lifts `seatDown`, `downText` and the functions they call the same way, with
  only `STANDARD`, `CANNOT_SERVE`, `HOLD_CAUSE`, `DOWN_ENDS`, `CEIL_FAMILIES`,
  `H_HOUR`, `nowMs`, `num`, `sortedWindows` and `STAMP_MODES` defined.
  `TestPageWarnsWhenNoOtherSeatIsFree` lifts `loneNote` and the functions it
  calls the same way, with only `STANDARD`, `CANNOT_SERVE`, `CEIL_FAMILIES`,
  `H_HOUR`, `state`, `nowMs`, `num`, `sortedWindows` and `routingAuths`
  defined. `TestPageWarnsInOnePlace` lifts `refreshSeatMenu`, with everything
  it calls stubbed.
  `TestPageMergesWhatTheRouteLeftOut` lifts `heldQuery`, `mergeHeld` and
  `familyResults` the same way, with nothing defined, and holds what they
  merge to the route's whole answer. `TestPageRestoresOnlyEscapedText` lifts
  `unescapeHost`, `hostEscapes`, `routeError` and `fetchJSON` the same way,
  with only `HOST_ENTITIES`, `HOST_MOUNT`, `state` and a stub `fetch` defined.
  `TestPagePhoneColumnsFit` lifts `gapX`, `gutterFloor`, `gutterFor`,
  `untilText`, `briefText` and `durText` the same way, with the page's own
  `GUTTERS`, `gutter`, `PHONE_W`, `LANE_NAME_X` and `RESET_ICON_PX`
  declarations and those on their lines. `TestPagePhoneNoteFits` lifts `phoneNote`,
  `downGlyph` and the texts a note counts down in, with `NOTE_H`'s line and
  `DOWN_ENDS`, and stubs `svg`, `svgText`, `pauseGlyph`, `CROSS_GLYPH`,
  `downText` and `STAMP_MODES`. `TestPageRanksBreakTiesInPayloadOrder` lifts
  `rankAuths` and `firstEligible`, with `seatOrderByID` defined and
  `famScore`, `sessionOnly` and `opHeld` stubbed. `TestPageReturnsByDay` lifts
  `returnDays`, `dayName` and `nameEnd` the same way, with nothing defined.
  `TestPageTierHeadings` lifts
  `tierText` and the functions it calls, with `SKIP_CAUSES`, and stubs the
  score and hold lookups. `TestPageBindingsSayWhatMoves` lifts `bindMoves` and
  the functions it calls, and stubs the same lookups.
  `TestPageKeysReadTheSeatsTheyDescribe` lifts `windowKeyText`, `keepsSeats`
  and `familiesOf` with the functions they call, and stubs the labels. `TestPageFocusFollowsAFoldedChip` lifts
  `restoreFocus`, with a stub `document`.
- This host's share of a weekly window is an estimate
  (`internal/runtime/hostspend.go`): spend at list price times a rate
  `LearnSpendRates` takes from the low side of the pool's seat-days, because
  use from elsewhere only ever raises a seat-day's use per dollar. A seat-day
  on which the window filled teaches nothing. The page
  caps it at each seat's own rise per local day (`shareRises`), so days, weeks
  and spans add up. A model's wrong entry in `listPrices` skews it.
- The local API's JSON is a published format, documented field by field in
  `docs/local-api.md`. Adding a field, or a new value of a field, keeps
  `web.LocalAPIVersion`; removing a field or changing its meaning raises it.
  Update the doc with either.
- `internal/web/index.html` holds no NUL or CR byte: the CSP hashes the inline
  script from the file's bytes, and the HTML tokenizer rewrites both
  (`TestPageHoldsNoRewrittenByte`). The library embeds the file as the build
  runner checked it out, so `.gitattributes` checks every text file out with
  LF, where git on a Windows runner would write CRLF, and every CI and release
  build runs that test before it builds.
- `docs/logo.svg` is the plugin store listing's `logo`, which the registries
  fetch from `main` by URL, so the file keeps its path. `index.html` carries
  the same bytes as its favicon, and `TestFaviconIsTheLogo` prints the line to
  paste there after the logo changes.
- `go.mod` pins the Go toolchain with a `toolchain` directive, and govulncheck
  (`vuln.yml`) judges that toolchain's standard library: a standard-library
  finding is fixed by raising the pin, a dependency finding by raising that
  module's requirement.
- Both workflows set `MACOSX_DEPLOYMENT_TARGET` to the oldest macOS the pinned
  Go supports (12.0 for Go 1.25 and 1.26), and the release fails a macOS
  library recording another minimum. A toolchain that drops a macOS release
  raises the target and the minimums `docs/install.md` states with it.
- The darwin/amd64 library builds with Go compiled from upstream source plus
  `.github/scripts/go-tls-slot.patch`, which moves the runtime's goroutine
  pointer from TSD slot 6 (`%gs:0x30`) to slot 11 (`%gs:0x58`). Stock Go puts
  every runtime in slot 6, so a stock-built plugin reads CLIProxyAPI's
  goroutine on host threads and corrupts the host's heap; the other platforms
  give each runtime its own slot and build with stock Go. Every library built
  with this patch shares slot 11, so an Intel host holds at most one of them
  and no stock-built Go plugin. `build-darwin-amd64.sh` refuses a `toolchain`
  pin other than its own `GO_VERSION`, so raising the pin means setting that
  version and its source checksum and confirming the patch still applies. The build fails on any
  `%gs:0x30` access, and the release publishes the library only after
  `load-test-darwin-amd64.sh` loads it into the official CLIProxyAPI on
  `macos-15-intel`.

## Releasing

Every release keeps the plugin store's install contract. It ships
`checksums.txt` and one `claude-seat-pacer_<version>_<goos>_<goarch>.zip` for
each of darwin amd64/arm64, linux amd64/arm64 and windows amd64, each holding
the library at its root, and `release.yml`'s assemble step fails on any other
set. The resource route serves the static page alone
(`TestManagementRegisterDeclaresRoutesAndResources`,
`TestManagementAdapterStripsResourcePrefix`): new data or actions go on a
management route behind the key. The local API, off by
default, is the one way to the plugin's data that the management key does not
guard; file permissions guard it instead. It is a read-only Unix socket only
the host's own user can open, serving the status page's masked seat figures,
the seat one conversation is on, and each seat's use per dollar.

1. Set `pluginVersion` in `main.go` to the new version and merge it to `main`.
2. On an up-to-date, clean `main`, run `make release-tag`. It refuses another
   branch, a dirty tree, a `main` that differs from `origin/main`, or a
   version already tagged, then pushes `v<version>`.
3. `release.yml` builds and checks every platform and publishes the release.
   Releases are immutable and their tags cannot move, so a mistake ships as the
   next version.
4. Verify the published zips with the commands in `SECURITY.md`, and run the
   plugin registry's Validate workflow (`workflow_dispatch`) to confirm the
   release installs on every platform. Plugin Store installs offer the update
   within about an hour; the operator applies it with Update, and the new file
   loads without a host restart; a macOS host older than 8.0.31 then needs
   one, as `docs/install.md` says.
5. When the release raises the oldest supported CLIProxyAPI, update the
   "Minimum host" the plugin registry's README gives.

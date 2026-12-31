# Privacy and data

The plugin calls the usage endpoint at `usage-url` set in
[Configuration](configuration.md), through the host's HTTP client with each
seat's OAuth token, which the host already holds. When you use a limit reset
from the status page, it also calls the reset endpoint on the same host,
`/api/organizations/<organization>/reset_rate_limits`, with that seat's token
and the organization id its credential file names, sending the grant
program, the grant id and a random request id; it calls it at no other time.

The status page leaves out account addresses, file paths and network
addresses, so it is safe to put on a screen. An email is masked to its first
letter and its domain, and a `note` appears as written. Credential ids,
conversation keys and the ids that tell login teams apart are keyed by a
secret in `page-id.key` beside
`history.json`; deleting that file changes every published id. The `status`
management route, listed in [Status page](status-page.md), serves everything
unreduced, behind the same key.

On macOS and Linux, turning on `web.socket` (off by default) while
`web.enabled` is on makes the plugin also serve a Unix socket, `api.sock`,
beside `history.json`. It answers `GET /api/seats?session=<Claude Code session
id>&model=<model>` with the seat that session is bound to and every seat's
windows and limit resets, in the page's form: masked names, keyed-hash ids and the page's
warnings. It adds each seat's use per dollar, worked out from the token counts
on the responses the plugin sees, priced at list price. The plugin keeps the
dollar amounts behind it as hourly totals per seat, in memory only, and reads
the last day of them. [Local API](local-api.md) describes the answer. It never listens
on the network: the plugin makes its directory the host user's alone (no group
or other permission, owned by that user, not a link) and the socket `0600`, so
only the user the host runs as can connect, the user who can already read
`history.json`. A failure to bind it is a status-page warning. Windows, and a
host with no home directory to keep the plugin's data in, serve no socket.

`~/.cli-proxy-api/plugins/claude-seat-pacer/history.json` keeps per-seat
utilization samples and each seat's last reading across restarts: credential
ids (file names or account emails), timestamped fractions, each window's reset
time, when a window cleared before its reset, when the provider refused each window and what ended each refusal, and
when the plugin saw each seat's current login made, with a digest of the
device id that login left. To tell a seat's login, the plugin reads four
fields of its credential file, `expired`, `last_refresh`, `organization_name`
and `claude_device_ids`; the device id is random, so its digest reveals
nothing. The team name appears on the status page so you know which
organization to pick when logging in again, with any email address in it
masked as the seat's is.
An unreadable file is set aside as `history.json.corrupt-<unix-ts>`, with
`-1`, `-2` and so on added when that name is taken, and a fresh one starts.

`spend.state` in the same directory keeps this host's share of the use in
Over time across restarts. It holds only what the requests through this host
cost at list price: dollars by credential id, hour and model family, for the
last 90 days. The plugin writes it when the host stops the plugin and, while
requests come in, at a usage poll at most once every five minutes. It follows
`persist-history`. A file that does not parse, or is of another format, is
set aside as `spend.state.corrupt-<unix-ts>`.

`bindings.state` in the same directory keeps the live conversation bindings
across a plugin update or host restart: for each, the provider, model,
conversation key, credential id, when it was made and last used, and its hit
count. A conversation key is a digest of the ids the client sends or of the
conversation's opening, never the text itself. The plugin writes it when the
host stops the plugin and, while the bindings change, at a usage poll at
most once every five minutes. The file follows
`affinity.persist`, not `persist-history`; with the plugin, `affinity.persist`
or `affinity.enabled` off, or a config block the plugin cannot parse, the
plugin deletes it when the host next stops the plugin.

`boosts.state` in the same directory keeps the live boosts and up to 64 ended
ones per credential: for each, the credential id, its span, the model family
it covers when it covers one family alone, when it was set, when it ends or
ended and how, and for a span to the next reset, the window whose reset ends
it. The same file holds each seat's ceilings: for each window with a level,
the level, its span, when the span began and when it ends; and each live
pause: the credential id, its span, when it was set, when
it ends, and the window whose reset ends it. The plugin rewrites the file at
every boost, ceiling or pause change and when a window's early reset ends a
span, and drops a credential's boosts, ceilings and pause once two host
listings in a row leave the credential out. A boost that runs out on its own
stays in the file as live until the next change, and reads as ended from when
it ran out. The plugin deletes the file at a change that leaves it nothing to
hold. A file that does not parse is set aside as
`boosts.state.corrupt-<unix-ts>`, with a `-N` counter added when that name
is taken; one the plugin cannot read, or of a newer
format, it leaves untouched and writes nothing over until it can read it.
The plugin never removes the `.corrupt-*` copies it makes of these files;
delete them when you no longer need them.

Uninstalling the plugin leaves these files in place; delete the directory to
remove them. The directory sits under the host's auth directory by default,
and the host loads every `.json` file there as a credential, so `history.json`
shows up in the Management Center's auth file list with provider "unknown".
It holds no credential; deleting it there deletes the plugin's history.

No token, refresh token or request body is ever logged, and an error that
would carry a token is scrubbed first.

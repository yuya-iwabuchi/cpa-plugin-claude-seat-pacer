# <img src="docs/logo.svg" width="28" height="28" alt=""> Claude Seat Pacer

**Spend every Claude seat's weekly quota before it resets, without breaking
prompt caches.**

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) plugin that
picks which of your Claude logins (seats) takes each new conversation, and
keeps it there.

[Install](#install) · [How it decides](#how-it-decides) ·
[Status page](#the-status-page) · [Docs](#documentation)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/hero-dark.png">
  <source media="(prefers-color-scheme: light)" srcset="docs/hero-light.png">
  <img src="docs/hero-light.png" width="900" alt="Three seats on the status page. seat-1 is the next pick, 4.3 points behind its 7d Standard plan. seat-2 is 5.3 points ahead. seat-3 is full and takes no new conversations until it resets in under 12 hours.">
</picture>

## Why

Every seat's weekly quota resets on its own schedule, and whatever you haven't
used by then is gone. CLIProxyAPI's round-robin and fill-first can't see that
one seat resets tonight with 40% left while another has five days to go.

And you can't just move running conversations around. Most of a long
conversation's input is cached, and the cache belongs to the seat's
organization. Move a conversation to another organization and it pays full
price for everything it has already sent.

I run Claude Code on several seats and kept watching quota expire unused,
so I wrote this.

## How it decides

Each seat gets a plan for its week, and each new conversation goes to the seat
with room that is furthest behind its plan. By default the plan is a straight
line that reaches 100% at about day 6.4 of 7 and keeps climbing to 110% at the
reset, so a seat still holding quota near its reset falls behind and gets
picked sooner. Boosted seats go first. After them come seats with no weekly cap
on the requested model, paced on their 5-hour window instead.

Using up a 5-hour window fast counts against a seat. A burst of work spreads
out before one seat's window fills and its conversations have to move.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/current-window-dark.png">
  <source media="(prefers-color-scheme: light)" srcset="docs/current-window-light.png">
  <img src="docs/current-window-light.png" width="780" alt="The Current window chart for 7d Standard: each seat's use this week against the plan line, which reaches 100% at day 6.4 and 110% at the reset. Below, seat-1 ranks first at 4.3 points behind and on course to leave 60% unused, seat-2 is 5.3 points ahead, and seat-3 is full.">
</picture>

Here seat-1 is 4.3 points behind, so it gets the next conversation.

A conversation stays on its seat while it's active, unless that seat can't
serve it or a seat with a higher `priority` is free again. By default it keeps
the seat through plugin updates and clean restarts. A new subagent joins its
parent's seat, unless that seat is using up its 5-hour window too fast.

The plugin sends no test prompts. It polls Anthropic's usage endpoint every two
minutes by default and reads the rate-limit headers on your own responses, so
a pick never waits on the network. [How it picks](docs/how-it-picks.md) covers
the rest.

## The status page

The plugin adds a page to the Management Center that shows which seat is next
and why. There you can:

- reshape the plan with a preset or by dragging points, and see which seat
  would go next before you save
- boost a seat to the front of the queue, cap it at a level on any window, or
  pause it
- use a limit reset Anthropic has granted a seat
- log a seat back in before its login runs out
- see whether the pool has enough seats

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/plan-editor-dark.png">
  <source media="(prefers-color-scheme: light)" srcset="docs/plan-editor-light.png">
  <img src="docs/plan-editor-light.png" width="780" alt="Tune the plan with an unsaved S-curve draft that spends slow at both ends and fastest midweek, full by day 6.4. The preview says the next Standard pick would be seat-2 instead of seat-1.">
</picture>

An S-curve draft would hand the next pick to seat-2 before you save.

## Install

You need CLIProxyAPI 7.3.7 or newer, with your Claude logins added to it.

1. Turn plugins on and set a management key for the status page. Keep any
   key or plugin directory you already have:

   ```yaml
   management:
     secret-key: "<a long random string>"
   plugins:
     enabled: true
     dir: "~/.cli-proxy-api/plugins"
   ```

   Before CLIProxyAPI 8.0, `management` is `remote-management`.
2. If the key is new, restart CLIProxyAPI. Then install Claude Seat Pacer from
   the Plugin Store in the Management Center. It loads without a restart.
3. Open **Claude Seat Pacer** in the Management Center and enter the
   management key. Start a new conversation through CLIProxyAPI and look for
   **new pick** in the **Routing log**, with the seat that took it.

Nothing else needs setting up. The plugin paces the seats that share a
`priority`, highest first, and seats share one until you set it
([Configuration](docs/configuration.md)).

## Privacy

The plugin sends seat tokens to two places only: the usage endpoint on each
poll, and the limit-reset endpoint when you use a reset. Both are on
`api.anthropic.com` by default. The plugin never logs a token or a request
body. The status page shows no data without the management key, and it masks
emails. History, bindings, boosts, ceilings and pauses stay in files on the
host. See [Privacy
and data](docs/privacy.md).

## Documentation

- [How it picks](docs/how-it-picks.md)
- [Status page](docs/status-page.md)
- [Configuration](docs/configuration.md)
- [Install](docs/install.md): manual installs and building from source
- [Local API](docs/local-api.md): the seat a session is on, for a status line
- [Privacy and data](docs/privacy.md)
- [Troubleshooting](docs/troubleshooting.md)
- [Security](SECURITY.md): reporting a vulnerability, verifying a release

## Contributing

Bug reports and questions go to
[Issues](https://github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/issues).
Please open an issue before writing code, and see
[CONTRIBUTING.md](CONTRIBUTING.md) for the build and commit conventions.

## License

MIT, see [LICENSE](LICENSE). Attributions are in [NOTICE](NOTICE) and
[THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES).

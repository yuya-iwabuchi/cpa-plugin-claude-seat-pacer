# Install

The host must be CLIProxyAPI 7.3.7 or newer; the plugin is tested against
7.3.7, 7.3.10, 7.3.15, 8.0.4, 8.0.13, 8.0.15, 8.0.20, 8.0.35, 8.0.44, 8.1.27,
8.1.36 and 8.1.40. Ending a cooldown that an early quota reset made stale
needs 8.0.12 or newer.

## From the Plugin Store

Claude Seat Pacer is in CLIProxyAPI's official plugin store, so there is no
source to add.

1. Turn plugins on (`plugins.enabled: true`; see
   [Configuration](configuration.md)).
2. Install Claude Seat Pacer from the Plugin Store in the Management Center. It
   checks the download against the release's checksums and loads it without a
   restart.
3. Click Update when a new release shows as one, within about an hour of its
   publication.

An install from the author's
[registry](https://github.com/yuya-iwabuchi/cpa-plugin-registry), made before
the plugin joined the official store, keeps updating from there while that
registry stays in your plugin sources. Moving it to the official store means
deleting the plugin in the Management Center, which drops its saved settings
and needs a host restart while the plugin is loaded, then installing it again.

The store records the installed version under `store:` in the plugin's config
block. The host then loads only that version and deletes the plugin's other
library files at its next start, so remove that key before installing by
hand.

## Other ways to install

Download your platform's zip from the [latest
release](https://github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/releases/latest)
and put the library in `~/.cli-proxy-api/plugins/<goos>/<goarch>/`, keeping
its file name. The libraries load on macOS 12, Windows 10, or Linux with glibc
2.34, or newer. [SECURITY.md](../SECURITY.md) shows how to verify the zip.

On an Intel Mac, the plugin cannot share the host with another Go plugin: the
library is built to keep its Go runtime apart from the host's, and a second
Go plugin, built either way, collides with it or with the host.

Or build from source, with Go 1.25 and a C toolchain. On an Intel Mac the
build first compiles a patched Go toolchain from source, which takes a few
minutes:

```sh
git clone https://github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer
cd cpa-plugin-claude-seat-pacer
make install   # PLUGIN_DIR overrides ~/.cli-proxy-api/plugins
```

A plugin installed by hand stays off until its config block enables it: set
`plugins.configs.claude-seat-pacer.enabled: true`, as
[Configuration](configuration.md) shows.

The host loads a library the next time it applies a config change, but only
from a file path it hasn't loaded before. After replacing a loaded file,
restart the host (`brew services restart cliproxyapi` on Homebrew).

## Updating and uninstalling

Uninstall by deleting the plugin in the Management Center. That removes the
library but leaves the files [Privacy and data](privacy.md) lists in
`~/.cli-proxy-api/plugins/claude-seat-pacer/`; delete that directory to remove
them. A new version keeps each open conversation on its seat while
`affinity.persist` is on, the default. Updating from 0.6.0 or earlier still
starts with no bindings, costing each open conversation one prompt-cache miss,
because those versions save none. CLIProxyAPI 8.0.31 and later keep each
version of the plugin they have loaded, an uninstalled or replaced one
included, in memory until the host restarts; a version no longer in use does
no work there. On a macOS host older than 8.0.31, restart the host after
updating, disabling or uninstalling the plugin: the Go library it unloads
leaves its signal handler behind, and a Go plugin loaded beside it, the
plugin's own new version included, can then hold a CPU core at 100% until the
restart.

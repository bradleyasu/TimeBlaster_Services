# Updating a Timeblaster remotely

How to check on and update a Timeblaster that is in someone else's home, on
their network, where you cannot SSH to it from your Mac.

The short version: **publish a release from your Mac, then paste one command
into the Timeblaster's Raspberry Pi Connect terminal.**

## The pieces

- **Raspberry Pi Connect** gives you a terminal on the Timeblaster from any
  browser at <https://connect.raspberrypi.com>, signed in with the Raspberry Pi
  account the device is registered to. It is installed and signed in, but
  **off** until the person who has the Timeblaster turns it on: Settings →
  Remote access in the companion app. They turn it on when you need it and off
  afterwards. Nothing else reaches the device from outside their home.
- **GitHub Releases** hold the programs to install. `make release` builds them
  on your Mac and publishes them, with a checksum for every file. The repository
  is public, so the Timeblaster downloads them without logging in to anything.
- **`timeblaster-update.sh`** (`scripts/timeblaster-update.sh`, shipped inside
  every release) runs on the Timeblaster and does the install: download, verify,
  back up, install, restart, health check, and roll back by itself if the health
  check fails.

## Updating

### 1. On your Mac: publish a release

Commit and push your changes first -- `make release` refuses to build anything
that is not committed and pushed, just as `make deploy` does, so what the
Timeblaster runs always matches a commit on GitHub.

```sh
make release
```

It cross-compiles, gathers the release files, writes `SHA256SUMS`, publishes the
GitHub Release (tagged `vYYYYMMDD-<commit>`, e.g. `v20261221-4645e62`), and
prints the exact command to paste. To choose the tag yourself:
`make release RELEASE_TAG=v20261221-fix-display`.

A release contains:

| File | Installed to | Notes |
| --- | --- | --- |
| `timeblasterd`, `timeblaster-wifi`, `tbctl` | `/usr/local/bin/` | Always all three together |
| `timeblaster-splash` | `/usr/local/bin/` | The boot and shutdown screen |
| `timeblaster-diagnose` | `/usr/local/bin/` | The diagnostics report -- see below |
| `tbdisplay.py` | `/usr/local/lib/timeblaster/` | The boot screen's helper |
| `nano-firmware.bin`, `nano-firmware.version` | `/usr/local/share/timeblaster/firmware/` | **Staged only** -- see Firmware below |
| `timeblaster-update.sh` | (run, not installed) | The installer |
| `SHA256SUMS` | (checked, not installed) | A checksum for every file above |

### 2. Ask for remote access

Have them open the companion app → Settings → turn on **Remote access**.

### 3. In the Pi Connect terminal: install it

Sign in at <https://connect.raspberrypi.com>, choose the Timeblaster, open a
**remote shell**, and paste the command `make release` printed:

```sh
curl -fsSLO https://github.com/bradleyasu/TimeBlaster_Services/releases/download/<tag>/timeblaster-update.sh && sudo bash timeblaster-update.sh <tag>
```

`sudo` asks for the `joctv` user's password. The installer then, stopping at
the first problem:

1. downloads every file in the release and checks it against `SHA256SUMS` --
   if anything does not match, it stops and **installs nothing**;
2. saves the programs it is about to replace in `/var/backups/timeblaster/`
   (the last three updates are kept);
3. installs the files;
4. restarts the Timeblaster's services and waits up to 90 seconds for
   `tbctl health` to report OK.

It ends by printing the versions now running and the health report. You want to
see `Updated to <tag>. The Timeblaster is healthy.` and every component `ok`.

If the health check does not pass, **it rolls back by itself**: it puts the
saved programs back, restarts, and says `The update was NOT kept.` Copy the
output so the problem can be looked at.

The TV goes blank for a few seconds during the restart, as it does in any
deploy. Alarms are unaffected unless one is due in that moment.

### 4. Turn remote access off again

Ask them to switch off Remote access in the app.

## Rolling back by hand

To undo the last update -- say it installed cleanly but something is wrong that
the health check does not catch -- run, in the Pi Connect terminal, in the same
folder as before (or download `timeblaster-update.sh` from any release first):

```sh
sudo bash timeblaster-update.sh --rollback
```

It restores the programs saved before the most recent update, restarts, and
checks health. Run it again to step back further, up to the three updates kept.

## Diagnosing a problem

Run `timeblaster-diagnose` in the Pi Connect terminal and paste its report into
the conversation. How to run it, how to read it, where to look for each kind of
complaint, follow-up commands and known quirks are all in
[diagnosing.md](diagnosing.md).

## Checking on it without updating

In the Pi Connect terminal:

```sh
tbctl health                                   # every component's status
timeblasterd --version                         # the version running
journalctl -u timeblaster --since "-1h"        # the daemon's log, last hour
journalctl -u timeblaster-wifi --since "-1h"   # the network helper's log
sudo systemctl restart timeblaster-wifi timeblaster   # restart the services
```

The companion app's Settings → Restart Timeblaster does a full reboot, and they
can do that themselves.

## What an update does not change

The installer replaces programs and nothing else. It does **not** touch:

- `/etc/timeblaster/timeblaster.toml`, the configuration;
- systemd units, fonts, the TV screens' images, or anything else `setup.sh`
  installs;
- alarms, settings, media, or ErsatzTV.

A change that needs any of those -- a new config key with no default, a new or
changed service unit, new screen images -- cannot go out this way alone.
Handle those in person, or by running the specific commands in the Pi Connect
terminal, and say so in the release notes.

New config keys are safe to ship as long as they have defaults in
`config.Default()`: the daemon fills in what the file leaves out, and the
network helper ignores settings it does not use (see `config.LoadForHelper`).

## Firmware

The Nano's firmware **never installs itself**. A release stages the image; the
companion app then offers it in Settings → Clock firmware → **Update firmware**,
and nothing installs it until someone taps that. The app only works on the
Timeblaster's home network, so either the person who has it taps the button, or
it waits until you are there.

## Using ErsatzTV's web page remotely

ErsatzTV's web page (schedules, channels, playouts) is a full JavaScript app on
port 8409. The Pi Connect terminal is text only and the Timeblaster has no
desktop to share, so you can't open the page through Pi Connect itself. When you
need it, open a **temporary tunnel** from the Pi Connect terminal with
Cloudflare's free "quick tunnel". It needs no account. It gives you a random
public address for the page, and that address stops working the moment you stop
the tunnel.

**Know this first: ErsatzTV has no password.** While the tunnel runs, anyone
with the address can use ErsatzTV. The address is long and random and only lives
as long as the tunnel, so keep the session short, don't share the address, and
always stop the tunnel when you're done.

Nothing is installed: the program is downloaded to `/tmp`, run in the
foreground, and deleted afterwards. Nothing starts it at boot.

### Start it

In the Pi Connect terminal (remote access on, as for an update):

```sh
curl -fsSL -o /tmp/cloudflared https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-arm64 \
  && chmod +x /tmp/cloudflared \
  && /tmp/cloudflared tunnel --no-autoupdate --url http://localhost:8409
```

After a few seconds it prints a box with an address like
`https://some-random-words.trycloudflare.com`. Open that in your own browser and
it's ErsatzTV, as if you were on their Wi-Fi. Leave the terminal open: the
tunnel lasts as long as that command runs.

### Stop it

Press **Ctrl-C** in the terminal, then remove the program and check that nothing
is left running:

```sh
rm -f /tmp/cloudflared; pgrep -a cloudflared || echo "tunnel stopped"
```

If it prints anything other than `tunnel stopped` (say the browser tab closed
before you pressed Ctrl-C), run `pkill cloudflared`, then check again.

### While you're in there

- Changes to a schedule only reach the guide after its channel's playout is
  rebuilt. That's ErsatzTV's usual **Reset Playout** on the Playouts page.
- Renumbering or deleting channels changes what the channel knob tunes to.
  Check the TV section of a `timeblaster-diagnose` report afterwards.
- New shows or movies have to be on the Timeblaster before ErsatzTV can use
  them, and the tunnel doesn't help with copying large files. Media changes are
  still an in-person job.

## Things that cannot be done remotely

- **Wi-Fi changes.** If their Wi-Fi name or password changes, the Timeblaster
  drops off their network and no remote access can reach it until they run Wi-Fi
  setup again: hold the Wi-Fi button for five seconds, join the
  `TIMEBLASTER-SETUP` network, and pick their Wi-Fi. This is deliberate -- it
  never joins a network on its own.
- **Anything while Remote access is off**, or while the Timeblaster is off or
  off their network.

## Before relying on this

Practice once on a Timeblaster you can still reach directly: publish a release,
install it through the Pi Connect terminal, run `--rollback`, and install it
again, checking health each time. That was done before the first Timeblaster was
given away; do it again after any change to `timeblaster-update.sh` or the
`release` target.

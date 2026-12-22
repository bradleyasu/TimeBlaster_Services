# Diagnosing a Timeblaster problem remotely

How to find out what is wrong with a Timeblaster in someone else's home, where
the **Raspberry Pi Connect browser terminal is the only way in**: no SSH, no
direct network access, nobody technical at the device. Written as much for a
future Claude session as for a person -- it is the context needed to pick a
diagnosis up cold.

Fixing what you find is in [remote-updates.md](remote-updates.md).

## The process

1. **They turn on remote access.** The person who has the Timeblaster opens the
   companion app → Settings → **Remote access**. (It is off otherwise, by their
   choice; they turn it off again afterwards.)
2. **You open its terminal.** <https://connect.raspberrypi.com>, sign in with
   the Raspberry Pi account it is registered to, choose the Timeblaster, open a
   **remote shell**.
3. **Run the report:**

   ```sh
   timeblaster-diagnose          # the last 24 hours
   timeblaster-diagnose 3d       # longer, if the problem started earlier
   timeblaster-diagnose 2h       # shorter, if it just happened
   ```

   It asks for the `joctv` user's sudo password. It only reads -- it changes
   nothing -- and finishes in a few seconds.
4. **Share it.** Select everything from the report's first line down to "To
   share this report", copy, and paste it into the conversation.
5. **Answer follow-ups, if any.** The report is built to answer the usual
   questions up front, but a hard problem may need a specific log window or
   command; those come back as one command to paste into the same terminal,
   with its output pasted back. See [Follow-up commands](#follow-up-commands).
6. **Fix it** with a release, if it needs code changed -- see
   [remote-updates.md](remote-updates.md).

Tell them roughly **when** the problem happened ("the alarm didn't go off this
morning at 6:30"). It is the first thing to look up in the timeline.

## Reading the report

| Section | What it answers |
| --- | --- |
| **Versions and uptime** | What is installed; whether all three programs match (they must); the firmware staged for the app's button; recent boots -- an unexpected boot means a power cut, a crash or someone unplugging it |
| **Health** | `tbctl health`: every component's status. Anything not `ok` is the first lead |
| **Timeline** | **Start here.** The events that explain everything else, oldest first, across every service: boots, services stopping, starting and crashing, updates (`sudo (joctv): ... timeblaster-update.sh`), alarms, button holds, Wi-Fi setup, the Wi-Fi itself dropping and reconnecting, Nano restarts (with `reason=`), USB resets, player restarts, playback stalls, clock sync. Repeats collapse to one line with `[xN, until HH:MM:SS]`. Line the symptom's time up against it |
| **Alarms** | Every alarm and its schedule, the next one, and each alarm firing over the last week: triggered, ringing, snoozed, dismissed, auto-stopped, failed |
| **Sound** | The alarm speaker (present? which card? volume?), the sounds available, where TV sound goes, and the default alarm sound -- flagged with `!!` if it does not exist |
| **TV** | The mode and channel on screen, whether ErsatzTV and the player are up, the channels, how far the guide reaches, how far each playout is built, and recent channel and mode changes |
| **Clock and controls** | Whether the system clock is synced; the Nano link (connected, live, reconnects, dropped writes, the firmware's own transmit drops, receive bytes and overflows, why it last restarted); the knob positions; recent button presses and mode turns |
| **Settings** | The app's settings |
| **Services** | Each service: running? restart count? running since when? |
| **System** | Disk, media size, memory, temperature, the power/throttling code decoded (under-voltage means a bad power supply or cable), load, the busiest processes, journal size |
| **Network** | Connected? Wi-Fi signal (under 40% is weak) and band; whether the router answers, name lookups work and the internet is reachable; whether remote access is on |
| **Warnings and errors** | Every warning and error in the window, grouped one line per kind with a count and first/last time, for the daemon, the network helper and ErsatzTV |
| **Kernel** | USB disconnects and resets, under-voltage, storage and out-of-memory trouble |

The full **bundle** -- complete logs for the window, state, alarms, the
configuration with secrets blanked -- is saved on the Timeblaster as
`/var/tmp/timeblaster-diagnostics-<time>.tar.gz` (the last five are kept). The
Pi Connect terminal cannot hand a file to your Mac, so the bundle is read with
follow-up commands rather than downloaded.

## Where to look, by complaint

| Complaint | Look at |
| --- | --- |
| **The alarm didn't go off** | Alarms: was it enabled, was the time right, does the history show it *triggered* at all? Timeline around that time: was the Timeblaster running (a boot or a stopped service then?), was the clock synced? Sound: was the speaker present, is the default sound flagged? Warnings: `no alarm sound`, `alarm playback failed`, `alarm audio device unavailable` |
| **The alarm rang but was silent** | Sound: `device_available`, `volume_percent`, `last_error`. Kernel: the USB speaker disconnecting. Warnings about the alarm player |
| **The TV is black or frozen** | TV: mode, channel, `player alive`, ErsatzTV reachable. Timeline: `mpv exited`, `playback has stopped advancing`, `giving up on a channel`, `lost contact with ErsatzTV`. ErsatzTV errors. Services: ersatztv restarts |
| **No sound from the TV** | Sound: where TV sound goes (HDMI or the clock's speaker -- the AUDIO knob switches it). Clock and controls: the audio knob's position |
| **The clock display is wrong, frozen, or shows no messages** | Clock and controls: Nano `connected`/`live`, `dropped_writes`, `last_error`; `nano` in Health. Timeline: `Nano link lost`, `the Nano has stopped taking input`, `Nano announced itself after restarting`. Warnings: `outbound queue was full` -- see the Dec 2026 USB fault below. The time itself: `System clock synchronized` |
| **Knobs or buttons do nothing** | Clock and controls: knob positions and recent presses (a press that never appears never reached the Pi); the Nano link |
| **Wi-Fi setup didn't start or cancel** | Timeline: `Wi-Fi button held; entering setup mode` / `...during setup; canceling` show exactly what each hold did. A hold just under five seconds counts as a tap |
| **It keeps restarting or rebooting** | Versions: recent boots. Timeline: `Main process exited [xN]`, `Start request repeated`. Services: restart counts. System: under-voltage, temperature. Kernel |
| **The "Later" cards are missing or short** | TV: how far the guide reaches (it is usually about two days ahead) and how far each playout is built |
| **It's offline / remote access won't connect** | Nothing can be read while it is off their network. If they changed their Wi-Fi name or password, it needs Wi-Fi setup again: hold the Wi-Fi button five seconds, join `TIMEBLASTER-SETUP`, pick their network |

## Follow-up commands

For questions the report does not answer. Each is pasted into the Pi Connect
terminal; paste the output back.

```sh
# The daemon's full log around a moment (adjust the times):
sudo journalctl -u timeblaster --since "06:25" --until "06:40" --no-pager

# Everything on the system around a moment, every service:
sudo journalctl --since "06:25" --until "06:40" --no-pager | grep -v NetworkManager | tail -150

# One subject across the saved bundle (newest bundle; change the grep):
tar -xzOf "$(ls -t /var/tmp/timeblaster-diagnostics-*.tar.gz | head -1)" --wildcards '*/timeblaster.log' | grep -i alarm | tail -80

# The whole timeline from the bundle, past the report's last 120 events:
tar -xzOf "$(ls -t /var/tmp/timeblaster-diagnostics-*.tar.gz | head -1)" --wildcards '*/timeline.txt'

# The live state, all of it:
tbctl -json state

# Restart the services (safe; the TV blanks for a few seconds):
sudo systemctl restart timeblaster-wifi timeblaster
```

The bundle's files: `report.txt`, `timeline.txt`, `journal-all.log` (every
service, the window), `timeblaster.log`, `timeblaster-wifi.log`,
`ersatztv.log`, `kernel.log`, `splash.log`, `state.json`, `health.json`,
`settings.json`, `alarms.txt`, `boots.txt`, `services.txt`, `installed.txt`,
`timeblaster.toml` (secrets blanked).

## Known quirks -- not new problems

Things that have been seen before, understood, and deliberately left alone.
Recognize them before chasing them.

- **The Nano's USB receive path wedging** (first seen Dec 11 2026). The Nano
  keeps sending but stops receiving; the clock display gets no messages and no
  time sync while knobs and buttons still work. Signs: `outbound queue was full`
  by the thousand, `Nano announced itself` every ten seconds. It now heals
  itself: the Pi resets the Nano's USB within seconds of a stuck write (timeline:
  `the Nano has stopped taking input`, `resetting the Nano's USB connection`),
  and the Nano restarts itself after two minutes of silence through an open port
  (`Nano announced itself after restarting reason=rx-recovery`). Only worth
  pursuing if it repeats and the recoveries do not clear it -- then the likely
  cure is updating the firmware's Arduino-ESP32 core (2.0.17 → 3.x). The report's
  `firmware_rx_overflows` says whether a receive-buffer overflow was involved.
- **One Nano restart after the Pi has been away a while.** When the Pi has not
  talked to the Nano for over 30 seconds (a reboot, a long service restart), the
  Nano's transmit-failure check can misfire once on its return:
  `Nano announced itself after restarting reason=tx-recovery`. The display
  blinks once; harmless.
- **"could not create the fallback alarm tone"**, rarely, right after rapid
  service restarts -- a timing race over the shared `/run/timeblaster` folder.
  The tone is only used if every real alarm sound is missing.
- **An occasional "the Nano is discarding frames it cannot transmit"** -- single
  frames minutes apart. PINGs repeat every two seconds; nothing is lost that
  matters.
- **A short guide horizon.** ErsatzTV publishes about two days of guide, so the
  standby screen's "Later" cards only reach that far.

## Rules that do not bend

- **Updates go out only as releases**, installed through the Pi Connect terminal
  ([remote-updates.md](remote-updates.md)). Nothing is copied to it over SSH.
- **Firmware never installs itself**; the app's Update button does it, on the
  Timeblaster's home network.
- **Nothing can change its Wi-Fi remotely**, and nothing should try: a mistake
  would take it off the network with no way back. Wi-Fi changes are its owner
  holding the Wi-Fi button.
- **Remote access is theirs to turn on and off.**

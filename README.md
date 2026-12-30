# Headless Space Engineers DS + Torch + web UI in Docker

Linux container that runs the SE Dedicated Server and Torch under Wine 11, with a web UI
(start/stop/restart, live logs, console command, players, staged config editing).

![The Overview page of the web UI: simulation speed, players online, CPU and memory, the player list with kick and ban, and the watchdog](docs/overview.png)

    1. Clone the repo: git clone https://github.com/ja-finn/space-engineers-ds.git
    2. docker compose up -d --build

    # UI: http://<host>:8080   (optional: GUI_PASSWORD in compose.yaml turns on HTTP basic auth: any username, that password)
    # first start downloads the DS (~9 GB) and Torch; progress shows in the UI's process log

    Prepare your world in single player, make a copy of your save and either docker compose cp ./MyWorld sedsd:/instance/Saves/MyWorld or upload through the GUI. The world can be zipped if uploading through the UI.   # folder that contains Sandbox.sbc, then press Start

Notes
- Log timestamps are UTC by default. For another time zone put `TZ=Europe/Oslo` (any tz database name) in a `.env` file next to `compose.yaml`, then `docker compose up -d`.
- Needs `/dev/ntsync` on the host (Linux 6.14+, `modprobe ntsync`; on Debian 13 use the backports kernel). It cuts idle CPU by about a fifth.
  On older hosts remove the `devices:` entry from `compose.yaml`; the server then runs with the slower standard Wine sync.
- Volumes: `ds` (game + Torch + logs), `steamcmd`, `instance` (worlds, server config, TorchRemote token).
- Edits are saved for the next start, or applied at once with "Save and restart". Settings > History can restore older versions.
- Pinned: Debian digest, Wine 11.0.0.0, winetricks 20260125, Torch build 407, TorchRemote 1.0.13 (all sha256-checked).
  Not pinnable: the DS itself (Steam) and steamcmd.
- The pins only decide what a fresh install downloads. Torch updates itself (and the DS and plugins) at start when
  "Get Torch updates" / "Get plugin updates" are on under Settings > Torch; both default to off.
- Stop = world save through TorchRemote. Torch itself ignores SIGTERM/SIGINT, so always stop through the UI or `docker stop` (the supervisor handles it).
- Logs page: every log by day, with search across days and download. Torch never deletes old logs; "Delete logs after" on that page does (off by default).
- `PUBLIC_ADDRESS` in `compose.yaml` is shown in the UI as the join address, ready to copy. Leave it out to hide it.
- The web UI has no user accounts. Do not expose the GUI to the internet.
- Changes to settings, mods, plugins and the chosen world wait for the next start; the yellow bar in the UI lists them all.

## Disclaimer
This project is not affiliated with or endorsed by Keen Software House, Torch, Valve or any plugin author. Space Engineers is
a trademark of Keen Software House s.r.o. The container downloads the Space Engineers Dedicated Server (through SteamCMD),
Torch, the TorchRemote plugin, Wine and winetricks/.NET when it is built or first started; none of them is part of this
repository, and each is subject to its own license and terms (including the Steam Subscriber Agreement and the Space
Engineers dedicated server terms). You are responsible for complying with them. Everything here is provided as is, without warranty.

## Unsupported setup
Running the Windows Space Engineers Dedicated Server and Torch under Wine is not supported by Keen Software House, the Torch
team or any plugin author. Do not report bugs to them unless you have reproduced the problem in a supported Windows
environment first. Problems that only happen here, such as crashes, hangs, slow shutdowns, Steam features that do not work
or odd Wine behaviour, are likely caused by this setup, so report them in this repository instead.

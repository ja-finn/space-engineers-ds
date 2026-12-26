#!/bin/bash
# Installs/updates the WINDOWS SE dedicated server (app 298740) with native Linux steamcmd.
set -eu
mkdir -p "$DS_DIR"
/opt/steamcmd/steamcmd.sh +@sSteamCmdForcePlatformType windows \
  +force_install_dir "$DS_DIR" +login anonymous +app_update 298740 validate +quit
ls -la "$DS_DIR/DedicatedServer64/SpaceEngineersDedicated.exe"

#!/bin/bash
# Idempotent first-run setup, called by run-torch.sh before every start. Installs only what is missing.
#   /ds       volume: Space Engineers DS (steamcmd), Torch, plugins, logs
#   /instance volume: worlds (Saves/), server config, TorchRemote.cfg
set -eu
DS_DIR=${DS_DIR:-/ds}; INSTANCE_DIR=${INSTANCE_DIR:-/instance}
# Pinned downloads; override via env to move to a newer build (then also set the matching *_SHA256).
TORCH_URL=${TORCH_URL:-https://build.torchapi.com/job/Torch/job/master/408/artifact/bin/torch-server.zip}
TORCH_SHA256=${TORCH_SHA256:-b19d5e2559ca55613f0e0c81f62317d6f0323654be395ff64959e45534a71ff8}
TORCHREMOTE_URL=${TORCHREMOTE_URL:-https://torchapi.com/plugin/download/284017F3-9682-4841-A544-EB04DB8CB9BA}
TORCHREMOTE_SHA256=${TORCHREMOTE_SHA256:-1275c4d4303608e26aef89372b1deaf711fa42b39c44f2e7516ec5297d6266a2}
say() { echo "[bootstrap] $*"; }

fetch() { # url sha256 dest
  local tmp; tmp=$(mktemp)
  curl -fsSL --retry 3 -o "$tmp" "$1"
  echo "$2  $tmp" | sha256sum -c - >/dev/null || { echo "[bootstrap] checksum mismatch for $1"; rm -f "$tmp"; return 1; }
  mv "$tmp" "$3"
}

mkdir -p "$DS_DIR" "$INSTANCE_DIR/Saves" "$INSTANCE_DIR/Mods" "$DS_DIR/Plugins"

# 1. Space Engineers Dedicated Server (about 9 GB; the first run takes a while)
if [ ! -f "$DS_DIR/DedicatedServer64/SpaceEngineersDedicated.exe" ] || [ "${UPDATE_DS_ON_START:-false}" = true ]; then
  say "installing/updating Space Engineers DS with steamcmd"
  install-ds.sh
fi

# 2. Torch
if [ ! -f "$DS_DIR/Torch.Server.exe" ]; then
  say "downloading Torch"
  d=$(mktemp -d); fetch "$TORCH_URL" "$TORCH_SHA256" "$d/torch.zip"
  unzip -q -o "$d/torch.zip" -d "$DS_DIR"; rm -rf "$d"
fi

# 3. TorchRemote plugin (the HTTP API the web UI talks to)
if [ ! -f "$DS_DIR/Plugins/TorchRemote.zip" ]; then
  say "downloading TorchRemote"
  fetch "$TORCHREMOTE_URL" "$TORCHREMOTE_SHA256" "$DS_DIR/Plugins/TorchRemote.zip"
fi

# 4. TorchRemote config: Internal listener (HttpSys is Windows-only) and a random token that never leaves the volume
if [ ! -f "$INSTANCE_DIR/TorchRemote.cfg" ]; then
  say "writing TorchRemote.cfg with a generated token"
  key=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
  cat > "$INSTANCE_DIR/TorchRemote.cfg" <<XML
<?xml version="1.0"?>
<Config xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xmlns:xsd="http://www.w3.org/2001/XMLSchema">
  <Listener>
    <UrlPrefix>http://+:8081/</UrlPrefix>
    <ListenerType>Internal</ListenerType>
  </Listener>
  <SecurityKey>$key</SecurityKey>
</Config>
XML
fi

# 5. A world is required. Torch cannot load without one, so stop here with a clear message if there is none.
world=$(find "$INSTANCE_DIR/Saves" -mindepth 2 -maxdepth 2 -name Sandbox.sbc -printf '%h\n' 2>/dev/null | head -1)
if [ -z "$world" ]; then
  say "NO WORLD FOUND. Copy a world folder (the one containing Sandbox.sbc) into $INSTANCE_DIR/Saves/<name>, then press Start."
  say "  e.g.  docker cp ./MyWorld sedsd:/instance/Saves/MyWorld"
  exit 3
fi

# 6. Server config: only created if missing, pointing at the first world found.
if [ ! -f "$INSTANCE_DIR/SpaceEngineers-Dedicated.cfg" ]; then
  say "writing a default SpaceEngineers-Dedicated.cfg for world $(basename "$world")"
  cat > "$INSTANCE_DIR/SpaceEngineers-Dedicated.cfg" <<XML
<?xml version="1.0"?>
<MyConfigDedicated xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xmlns:xsd="http://www.w3.org/2001/XMLSchema">
  <LoadWorld>Z:\\instance\\Saves\\$(basename "$world")</LoadWorld>
  <IgnoreLastSession>true</IgnoreLastSession>
  <ServerName>${SERVER_NAME:-Space Engineers Server}</ServerName>
  <IP>0.0.0.0</IP>
  <ServerPort>27016</ServerPort>
  <SteamPort>8766</SteamPort>
  <AsteroidAmount>0</AsteroidAmount>
  <AutoSaveInMinutes>5</AutoSaveInMinutes>
  <PauseGameWhenEmpty>false</PauseGameWhenEmpty>
  <Administrators />
  <Banned />
  <Reserved />
  <Mods />
</MyConfigDedicated>
XML
fi
say "ready"

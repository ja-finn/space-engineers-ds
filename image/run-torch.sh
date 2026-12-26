#!/bin/bash
# Torch (not Ignite) under Wine, headless. Unlike the vanilla DS, Torch creates a (WPF) window even with -nogui,
# so it needs an X server: start Xvfb directly (xvfb-run hung in this container).
set -u
bootstrap.sh || exit $?
cd "$DS_DIR"
[ -f Torch.Server.exe ] || { echo "Torch.Server.exe not found in $DS_DIR"; exit 1; }
export DISPLAY=:99
Xvfb :99 -screen 0 1280x1024x24 -nolisten tcp >/dev/null 2>&1 &
sleep 2
wine Torch.Server.exe -nogui -noupdate -localplugins -autostart -instancepath 'Z:\instance' -instancename Torch "$@" &
WPID=$!
trap 'echo "[run-torch] got TERM, forwarding"; kill -TERM $WPID 2>/dev/null' TERM
trap 'echo "[run-torch] got INT, forwarding"; kill -INT $WPID 2>/dev/null' INT
wait $WPID

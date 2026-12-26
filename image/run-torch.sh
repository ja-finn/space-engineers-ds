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
wine Torch.Server.exe -nogui -localplugins -autostart -instancepath 'Z:\instance' -instancename Torch "$@" &
WPID=$!
# Torch restarts itself after it has updated itself. That copy is detached from this shell, so signals are
# forwarded to every Torch process, and this script keeps running until the last one is gone.
fwd() { echo "[run-torch] got $1, forwarding"; kill -"$1" $WPID 2>/dev/null; pkill -"$1" -f 'Torch\.Server\.exe' 2>/dev/null; }
trap 'fwd TERM' TERM
trap 'fwd INT' INT
wait $WPID
RC=$?
while pgrep -f 'Torch\.Server\.exe' >/dev/null 2>&1; do sleep 1; done
exit $RC

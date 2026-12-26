#!/bin/bash
# usage: measure.sh [seconds]  -- CPU use of the sedsd container, % of one core
N=${1:-60}
CG=$(sudo find /sys/fs/cgroup -type d -name "docker-$(sudo docker inspect -f '{{.Id}}' sedsd).scope")
P=$(pgrep -f '^Z:.*Torch.Server.exe'|head -1); W=$(pgrep -n wineserver)
t(){ sudo awk '/^(usage|user|system)_usec/{printf "%s ",$2}' $CG/cpu.stat; for p in $P $W; do sudo sed 's/.*) //' /proc/$p/stat | awk '{printf "%s ",$12+$13}'; done
 T=$(ls /proc/$P/task | while read x; do echo "$(sudo sed 's/.*) //' /proc/$P/task/$x/stat | awk '{print $12+$13}') $x"; done | sort -rn | head -1 | cut -d' ' -f2); sudo sed 's/.*) //' /proc/$P/task/$T/stat | awk '{printf "%s ",$12+$13}'; awk '/^ctxt/{print $2}' /proc/stat; }
a=($(t)); sleep $N; b=($(t))
echo "${a[@]} ${b[@]}" | awk -v n=$N '{printf "total %.1f%% (user %.1f sys %.1f) | Torch %.1f  wineserver %.1f  mainthread %.1f | csw/s %d\n",($8-$1)/1e4/n,($9-$2)/1e4/n,($10-$3)/1e4/n,($11-$4)/n,($12-$5)/n,($13-$6)/n,($14-$7)/n}'
curl -s localhost:8080/api/state | grep -o '"simSpeed":[0-9.]*\|"status":[0-9]' | tr '\n' ' '; sudo docker stats --no-stream --format '{{.MemUsage}}' sedsd

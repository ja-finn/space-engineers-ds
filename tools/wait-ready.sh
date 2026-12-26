#!/bin/bash
# waits until the server is running, then ~100 s more so the load settles
for i in $(seq 60); do curl -s localhost:8080/api/state | grep -q '"status":2' && break; sleep 3; done; echo "ready after ~$((i*3))s"; sleep 100

#!/bin/bash
# Guest I/O continuity logger for the NVMe-oF live-migration test.
# Appends one timestamped line per second to ~/io-log.txt; a gap >2s between
# consecutive lines would indicate an I/O stall during migration handoff.
LOG=/home/rhel/io-log.txt
while true; do
  ts=$(date +%s.%N)
  if dd if=/dev/zero of=/home/rhel/io-test.bin bs=4k count=1 conv=fsync status=none 2>/dev/null; then
    echo "$ts write+fsync ok" >> "$LOG"
  else
    echo "$ts write+fsync FAIL" >> "$LOG"
  fi
  sync
  sleep 1
done

#!/usr/bin/env bash
# Installs packages on a GitHub Ubuntu runner: apt-install.sh [apt-get option]... <package>...
#
# The runner's first mirror, Azure's, sometimes serves packages at about 50 kB/s, over one
# connection or over every one the runner opens. Bytes keep arriving, so apt's timeout, its
# retries and its failover to the next mirror never act. The download therefore runs alone,
# in turns: one still going after 30 seconds is cut, and the next goes on over a new
# connection, keeping the packages already fetched. After the second cut the Azure mirror
# leaves the list, for the job's later installs too, and the Ubuntu archive behind it serves.
# 40 MB takes about 3 seconds at full speed.
#
# The install is never cut. It downloads whatever the turns left, and any other apt error
# is its own to report.
set -euo pipefail

sudo apt-get update
for turn in 1 2 3 4; do
  rc=0
  sudo timeout 30 apt-get install -y --download-only "$@" || rc=$?
  [ "$rc" -eq 124 ] || break # timeout's status for a command it cut
  echo "::warning::apt was still downloading after 30s (turn $turn), trying a new connection"
  if [ "$turn" -eq 2 ]; then
    sudo sed -i '/azure/d' /etc/apt/apt-mirrors.txt || true # a runner with no such list keeps its own mirror
  fi
done
# apt and needrestart both prompt on a machine without a terminal if left to their defaults,
# and a prompt blocks with no output until the step's limit.
sudo DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a apt-get install -y "$@"

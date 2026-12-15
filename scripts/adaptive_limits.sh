#!/usr/bin/env bash
# Only change a newly delegated user scope, never the caller's cgroup.
set -eu
if [[ ${1:-} != --delegated ]]; then
    # Keep Bash substitutions out of systemd-run's argument expansion.
    exec systemd-run --user --scope -q -p Delegate=yes -p CPUQuota=1600% -p MemoryMax=4G \
        bash "$0" --delegated "${1:?provide the tasks test binary}"
fi
root=/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup)
if [[ $root != */run-*.scope || ! -w $root/cgroup.subtree_control || $(<"$root/cgroup.procs") != "$$" ]]; then
    echo "Expected a private delegated user scope" >&2
    exit 1
fi
leaf=$root/fl08-$$
mkdir "$leaf"
echo $$ > "$leaf/cgroup.procs"
echo "+cpu +memory" > "$root/cgroup.subtree_control"
unset GOMAXPROCS
export FETCHLANE_ROLLOUT_LEAF="$leaf" FETCHLANE_ADAPTIVE_RESOURCES=1
exec "$2" -test.run '^TestRolloutLimits$' -test.timeout 90s -test.v

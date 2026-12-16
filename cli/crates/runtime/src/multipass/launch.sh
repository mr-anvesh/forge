#!/bin/bash
# Run by root in the guest. No configuration in Multipass arguments,
# the systemd unit definition, host environment, or host filesystem.
set -euo pipefail
umask 077
dir=$(mktemp -d /run/forge-launch.XXXXXXXX)
trap 'rm -rf -- "$dir"' EXIT
cat > "$dir/config"
test -s "$dir/config"
chown runner:runner "$dir" "$dir/config"
systemd-run --quiet --unit=forge-runner --uid=runner --gid=runner \
    --working-directory=/opt/actions-runner --setenv=HOME=/home/runner \
    --property="RuntimeMaxSec=$1" --property=StandardOutput=null \
    --property=StandardError=null /bin/bash -c '
    set -euo pipefail
    config=$(cat "$1/config")
    rm -- "$1/config"
    export ACTIONS_RUNNER_INPUT_JITCONFIG="$config"
    exec ./bin/Runner.Listener run
' forge-runner "$dir"
# Do not unlink the input until the service has consumed it.
for i in {1..100}; do
    if [[ ! -e "$dir/config" ]]; then
        systemctl is-active --quiet forge-runner
        exit 0
    fi
    sleep 0.1
done
exit 1

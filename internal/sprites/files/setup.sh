#!/usr/bin/env bash
# Makes a fresh Sprites 2 sprite (created with --init systemd) a base for
# claudeflow: a GitHub Actions runner base, or with SKIP_RUNNER=1 the base of a
# repository's agent sandbox image. claudeflow pushes this file and nft-nofib beside it into the
# sprite and runs it as root; every runner the repository's jobs get is a fork
# of the checkpoint taken afterwards.
set -euxo pipefail
here=$(cd "$(dirname "$0")" && pwd)
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
# podman, and NOT docker.io or docker-compose-v2: dockerd sets the FORWARD
# policy to drop, which breaks podman's networking.
apt-get install -y -qq --no-install-recommends podman podman-compose aardvark-dns catatonit uidmap passt \
  fuse-overlayfs nftables jq curl ca-certificates git unzip > /dev/null

# The Sprites 2 kernel has no nft `fib` expression, which netavark's port
# forwarding uses (`fib daddr type local`), so a container with a published
# port fails to start. nft is diverted to nft.real and wrapped by nft-nofib,
# which swaps that one match for the host's own IPv4 addresses. With it,
# podman's own firewall, NAT and `-p` work unmodified.
install -m 755 "$here/nft-nofib" /usr/local/sbin/nft-nofib
dpkg-divert --quiet --local --rename --divert /usr/sbin/nft.real --add /usr/sbin/nft
ln -sf /usr/local/sbin/nft-nofib /usr/sbin/nft
systemctl enable --now podman.socket

# Short image names (`image: postgres:18` in a Compose file) resolve to Docker
# Hub, as they do under Docker; Ubuntu's podman refuses them otherwise.
mkdir -p /etc/containers/registries.conf.d
printf 'unqualified-search-registries = ["docker.io"]\nshort-name-mode = "permissive"\n' \
  > /etc/containers/registries.conf.d/50-sprite.conf

# A compose provider for `podman compose` that needs no dockerd. podman-compose
# is installed too, for workflows that look for it by name.
cv=$(curl -fsSL https://api.github.com/repos/docker/compose/releases/latest | jq -r .tag_name)
curl -fsSL -o /usr/local/bin/docker-compose "https://github.com/docker/compose/releases/download/$cv/docker-compose-linux-x86_64"
chmod +x /usr/local/bin/docker-compose
# Scripts that say `docker` get podman.
ln -sf /usr/bin/podman /usr/local/bin/docker

# Everything from here on is the GitHub Actions runner, which an agent
# sandbox's base does not need.
if [ -n "${SKIP_RUNNER:-}" ]; then
  podman --version
  docker-compose version
  exit 0
fi

# The runner runs as root, so a job's podman is rootful: rootless podman fails
# on Sprites, where pasta cannot create its tap device.
rv=$(curl -fsSL https://api.github.com/repos/actions/runner/releases/latest | jq -r .tag_name | sed s/^v//)
mkdir -p /opt/actions-runner && cd /opt/actions-runner
curl -fsSL "https://github.com/actions/runner/releases/download/v$rv/actions-runner-linux-x64-$rv.tar.gz" | tar xz
./bin/installdependencies.sh > /dev/null || true

# One job per sprite: claudeflow writes /opt/actions-runner/jitconfig, through
# stdin, and starts this unit, which reads the file and removes it.
cat > /etc/systemd/system/actions-runner.service << 'UNIT'
[Unit]
Description=GitHub Actions runner (one JIT job)
After=network-online.target
ConditionPathExists=/opt/actions-runner/jitconfig
[Service]
WorkingDirectory=/opt/actions-runner
Environment=RUNNER_ALLOW_RUNASROOT=1
ExecStart=/bin/bash -c 'export ACTIONS_RUNNER_INPUT_JITCONFIG=$(cat jitconfig); rm -f jitconfig; exec ./run.sh'
Restart=no
UNIT
systemctl daemon-reload
podman --version
docker-compose version
RUNNER_ALLOW_RUNASROOT=1 ./config.sh --version

#!/bin/sh
# Run as root during image baking, before this VM is placed behind the offline policy.
# Keep this digest synchronized with dispatch.DefaultRunnerImage (checked by Go tests).
set -eu
runner='ghcr.io/gm2211/grove-runner@sha256:206f7ef0cada2c22a1cd916dc065fde1154b3ac12e89e7f2cf19c0cfc86d5be6'

# This published image supports anonymous pulls. Do not copy registry credentials into the
# baked image or reuse the builder's Docker config. Failure to fetch it fails the image build.
umask 077
config_dir=$(mktemp -d)
trap 'rm -rf "$config_dir"' EXIT HUP INT TERM
docker --config "$config_dir" pull "$runner"
digests=$(docker --config "$config_dir" image inspect "$runner" --format '{{join .RepoDigests "\n"}}')
printf '%s\n' "$digests" | grep -Fx "$runner" >/dev/null

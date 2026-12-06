#!/usr/bin/env bash
# Offline smoke test of the Playwright Java toolchain image (containers.yml).
#   smoke.sh TOOLCHAIN_IMAGE SMOKE_IMAGE
# TOOLCHAIN_IMAGE is the published stage; SMOKE_IMAGE its `smoke` target.
# Both run as the verifier pod does: uid 1000, no network, a read-only root,
# /tmp as the only writable path, every capability dropped.
# CONTAINER selects the engine (docker by default; podman works too).
set -euo pipefail
toolchain=${1:?toolchain image}
smoke=${2:?smoke image}
engine=${CONTAINER:-docker}
# Size budget on the unpacked root filesystem, measured inside the container
# with du (as root, so nothing is skipped as unreadable). Engines report
# different sizes (podman: unpacked; docker with the containerd store, as on
# GitHub runners: compressed), so their figure is printed only. The image is
# about 1.43 GB unpacked and 0.57 GB compressed; the upstream Playwright Java
# image is about 1.5 GB compressed.
budget=${SIZE_BUDGET_BYTES:-1600000000}
scratch=/tmp:rw,exec,size=512m
run=("$engine" run --rm --network=none --read-only --user 1000:1000 --tmpfs "$scratch"
     --cap-drop=ALL --security-opt no-new-privileges)

echo "engine-reported image size: $("$engine" image inspect --format '{{.Size}}' "$toolchain") bytes"
size=$("$engine" run --rm --network=none --read-only --user 0:0 --cap-drop=ALL --cap-add=DAC_READ_SEARCH \
  --security-opt no-new-privileges --entrypoint du "$toolchain" -sbx /)
size=${size%%[[:space:]]*}
echo "unpacked root filesystem: $size bytes (budget $budget)"
[ "$size" -gt 100000000 ] || { echo "implausible size measurement: $size" >&2; exit 1; }
[ "$size" -le "$budget" ] || { echo "image exceeds its size budget" >&2; exit 1; }

# shellcheck disable=SC2016 # the script expands inside the container
"${run[@]}" "$toolchain" sh -eu -c '
  [ "$(id -u):$(id -g)" = 1000:1000 ] || { echo "not uid 1000" >&2; exit 1; }
  [ "$PLAYWRIGHT_BROWSERS_PATH" = /ms-playwright ] && [ "$PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD" = 1 ]
  java -version 2>&1 | grep -q "version \"25\."
  mvn -v | grep -q "^Apache Maven 3\.9\.12 "
  [ -x /usr/local/bin/mvn ]
  # The verification runner passes no image variables (no JAVA_HOME): only its
  # fixed PATH (repositorytests.searchPath), HOME, TMPDIR, LC_ALL, TZ and CI.
  env -i PATH=/usr/local/go/bin:/usr/local/cargo/bin:/opt/java/openjdk/bin:/usr/local/bin:/usr/bin:/bin \
    HOME=/tmp TMPDIR=/tmp LC_ALL=C.UTF-8 TZ=UTC CI=1 mvn -v | grep -q "^Java version: 25\."
  grep -qx "playwright=1.61.0" /ms-playwright/.toolchain-info
  # Chromium, its headless shell and FFmpeg only: no Firefox or WebKit.
  for entry in /ms-playwright/*; do
    case "${entry##*/}" in
      chromium-[0-9]*|chromium_headless_shell-[0-9]*|ffmpeg-[0-9]*) [ -f "$entry/INSTALLATION_COMPLETE" ] ;;
      *) echo "unexpected browser entry: $entry" >&2; exit 1 ;;
    esac
  done
  ls -d /ms-playwright/chromium-[0-9]* /ms-playwright/chromium_headless_shell-[0-9]* >/dev/null
  # Nothing in the image is writable by the verifier user outside /tmp.
  [ -z "$(find /ms-playwright /opt/maven -writable -print -quit 2>/dev/null)" ]
  # Launch the headless shell directly, offline.
  shell=$(ls /ms-playwright/chromium_headless_shell-*/chrome-headless-shell-linux64/chrome-headless-shell)
  "$shell" --no-sandbox --disable-dev-shm-usage --disable-gpu --dump-dom \
    "data:text/html,<p id=t>offline-ok</p>" 2>/dev/null | grep -q offline-ok
  echo "toolchain contents: ok"
'
# Launch Chromium through Playwright itself (driver 1.61.0).
"${run[@]}" "$smoke"
echo "playwright launch: ok"

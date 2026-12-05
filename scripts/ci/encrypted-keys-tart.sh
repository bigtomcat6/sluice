#!/usr/bin/env bash
# Headless Tart acceptance for the encrypted provider-key lifecycle.
#
# This host builds the integration test and every router wrapper, then sends
# only those prebuilt binaries to the disposable macOS VM. The guest has no Go
# toolchain or working DNS and therefore performs no download: it runs the test
# binary with the three fixture binaries supplied through the test's documented
# environment variables.
#
# Usage: scripts/ci/encrypted-keys-tart.sh [--output <new directory>]
#
# The Tart client defaults its result to ./tart-ci-results/<job> and prints the
# exact path. Set TART_CI_CLIENT to use another client script.
set -euo pipefail
export LC_ALL=C

here=$(cd -P -- "$(dirname -- "$0")" && pwd)
repo=$(cd -P -- "$here/../.." && pwd)
tart=${TART_CI_CLIENT:-"$HOME/.agents/skills/tart-macos-ci/scripts/tart_ci.py"}
baseline_commit=${ROUTER_EK_BASELINE_COMMIT:-da11fbc}
old_commit=${ROUTER_EK_OLD_COMMIT:-0293fc00a4b02eb206bf1abb740b309764a4aac7}

output_args=()
if [ $# -gt 0 ]; then
  if [ "$1" != "--output" ] || [ $# -ne 2 ]; then
    echo "usage: $0 [--output <new directory>]" >&2
    exit 2
  fi
  output_args=(--output "$2")
fi

[ "$(uname -m)" = arm64 ] || {
  echo "Tart guest is arm64; this host builds $(uname -m) binaries" >&2
  exit 1
}
command -v go >/dev/null || { echo "Go toolchain unavailable" >&2; exit 1; }
command -v git >/dev/null || { echo "Git unavailable" >&2; exit 1; }
[ -f "$tart" ] || { echo "Tart client unavailable: $tart" >&2; exit 77; }

work=$(mktemp -d "${TMPDIR:-/tmp}/sluice-ek-tart.XXXXXX")
trap 'rm -rf -- "$work"' EXIT
input=$work/input
binaries=$input/.ek-tart
mkdir -p "$binaries"

echo "building pinned Rust decision archive"
(
  cd "$repo"
  GOWORK=off go run ./scripts/build-ffi --target darwin/arm64
)

echo "building integration test binary"
(
  cd "$repo"
  GOWORK=off CGO_ENABLED=1 MACOSX_DEPLOYMENT_TARGET=26.0 go test -c -trimpath -o "$binaries/credential-lifecycle.test" ./tests/integration
)

echo "building current router wrapper"
(
  cd "$repo"
  GOWORK=off CGO_ENABLED=1 MACOSX_DEPLOYMENT_TARGET=26.0 go build -trimpath -o "$binaries/router-current" ./tests/integration/strict_loop/routerwrapper
)

# build_baseline <commit> <output>: extract the exact committed tree and build
# its ordinary wrapper. git archive uses local objects only.
build_baseline() {
  local commit=$1 output=$2 source
  source=$work/"source-${commit:0:12}"
  mkdir -p "$source"
  git -C "$repo" archive --format=tar "$commit" | tar -x -C "$source"
  (
    cd "$source"
    # Legacy revisions predate FFI; newer baseline overrides build their own archive.
    if [ -d scripts/build-ffi ]; then
      export CGO_ENABLED=1 MACOSX_DEPLOYMENT_TARGET=26.0
      GOWORK=off go run ./scripts/build-ffi --target darwin/arm64
    fi
    GOWORK=off go build -trimpath -o "$output" ./tests/integration/strict_loop/routerwrapper
  )
}

echo "building same-state baseline $baseline_commit"
build_baseline "$baseline_commit" "$binaries/router-baseline"

have_old=0
if git -C "$repo" cat-file -e "$old_commit^{commit}" 2>/dev/null; then
  echo "building pinned schema-14 baseline $old_commit"
  build_baseline "$old_commit" "$binaries/router-old"
  have_old=1
else
  echo "pinned schema-14 baseline unavailable; the test will skip only that subtest"
fi

run_script=$binaries/run.sh
# The guest script is emitted literally: these variables must expand inside the
# VM, not while this host script is being prepared.
# shellcheck disable=SC2016
{
  echo '#!/bin/zsh'
  echo 'set -euo pipefail'
  echo 'cd "$TART_CI_SOURCE_DIR"'
  echo 'export ROUTER_EK_CURRENT_BINARY="$TART_CI_SOURCE_DIR/.ek-tart/router-current"'
  echo 'export ROUTER_EK_BASELINE_BINARY="$TART_CI_SOURCE_DIR/.ek-tart/router-baseline"'
  if [ "$have_old" = 1 ]; then
    echo 'export ROUTER_EK_OLD_BINARY="$TART_CI_SOURCE_DIR/.ek-tart/router-old"'
  fi
  cat <<'RUN'
"$TART_CI_SOURCE_DIR/.ek-tart/credential-lifecycle.test" \
  -test.run '^TestEncryptedProviderKeysRealBinaryLifecycle$' \
  -test.v -test.count=1 2>&1 |
  tee "$TART_CI_ARTIFACTS_DIR/encrypted-key-lifecycle.log"
grep -q '^--- PASS: TestEncryptedProviderKeysRealBinaryLifecycle ' \
  "$TART_CI_ARTIFACTS_DIR/encrypted-key-lifecycle.log"
RUN
} >"$run_script"
chmod 0755 "$run_script"

# The guest sees TART_CI_SOURCE_DIR, not this host's input path.
# shellcheck disable=SC2016
python3 "$tart" run \
  --source "$input" \
  --no-git-metadata \
  --timeout 1200 \
  ${output_args[@]+"${output_args[@]}"} \
  -- /bin/zsh -lc '"$TART_CI_SOURCE_DIR/.ek-tart/run.sh"'

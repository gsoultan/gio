#!/usr/bin/env bash
# Fails if the workspace depends on anything but gio's crates and Gembit's,
# for any platform, for tests and build scripts too.
set -euo pipefail
cd "$(dirname "$0")/.."
allowed='gio-[a-z0-9-]+|kinetio(-[a-z0-9-]+)?|looma|bytesum|bytehunt'
if grep '^name = ' Cargo.lock | grep -vE "^name = \"($allowed)\"$"; then
  echo 'the crates above are not allowed in this workspace' >&2
  exit 1
fi
# A name alone could be anyone's: outside crates come from crates.io, or from
# Gembit's repositories.
if grep '^source = ' Cargo.lock | grep -vE '"(registry\+https://github.com/rust-lang/crates.io-index|git\+https://github.com/gsoultan/[^"]+)"$'; then
  echo 'the sources above are not allowed in this workspace' >&2
  exit 1
fi
cargo tree --locked --workspace --edges normal,build --target all --depth 2 > /dev/null # the lock file is current
echo 'only our own crates'

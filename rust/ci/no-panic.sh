#!/usr/bin/env bash
# Fails if the optimized code of anything on a request's path can reach a
# panic, or allocate. Such code has to call a function of core or alloc whose
# name says so.
#
#   ci/no-panic.sh [cargo flags, such as --target aarch64-apple-darwin]
set -euo pipefail
cd "$(dirname "$0")/.."
out=target/no-panic
rm -rf "$out"
# Without link-time optimization, every crate's machine code is in its own
# assembly file.
RUSTFLAGS="--emit=asm" CARGO_PROFILE_RELEASE_LTO=off \
  cargo build --locked --release --lib -p gio-no-panic --target-dir "$out" "$@"
mapfile -t files < <(find "$out" -name 'gio_*.s')

# Guard against checking nothing: each crate's file must hold code we know.
for name in gio_no_panic.*signature gio_crypto.*Sha256 gio_types.*BlobId gio_codec.*read_record gio_format.*Verifier gio_obs.*Logger gio_gf.*Coder; do
  if ! grep -qE "^_?_R?.*${name}.*:" "${files[@]}"; then
    echo "no code matches $name, so this proves nothing" >&2
    exit 1
  fi
done

bad='panick|unwrap_failed|expect_failed|slice_[a-z_]*fail|index[a-z_]*fail|len_mismatch_fail|option.*expect'
# gio-obs also holds the registry, the flags and the metrics page, which may
# allocate; tests/zero_alloc.rs covers the rest of it. gio-gf makes the tables of
# a layout once, and its decoder keeps its memory; the test of gio-node that
# counts allocations covers both.
allocates='__rust_alloc|__rust_realloc|handle_alloc_error|handle_error'
# Runs only when a destructor panics while another panic unwinds.
unreachable='panic_in_cleanup'
status=0
grep -nE "(call|jmp|bl|b|quad|xword)[a-z]*[[:space:]].*($bad)" "${files[@]}" | grep -v "$unreachable" && status=1
mapfile -t strict < <(printf '%s\n' "${files[@]}" | grep -vE '/gio_(obs|gf)')
grep -nE "(call|jmp|bl|b|quad|xword)[a-z]*[[:space:]].*($allocates)" "${strict[@]}" && status=1
if [ "$status" != 0 ]; then
  echo 'the calls above can panic or allocate' >&2
  exit 1
fi
echo "no panic and no allocation in ${#files[@]} files"

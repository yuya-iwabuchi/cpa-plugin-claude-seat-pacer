#!/usr/bin/env bash
# Usage: check-no-vex.sh <linux/amd64 library>
#
# Fails when the library holds a VEX- or EVEX-encoded instruction outside Go's
# text (runtime.text up to runtime.etext), where the C the external linker
# brings in lives. In 64-bit mode the bytes c4, c5 and 62 open an instruction
# only as a VEX or EVEX prefix, optionally after segment or address-size
# prefixes, so the first byte of each instruction decides it.
set -euo pipefail

library=$1
symbol() { nm "$library" | awk -v name="$1" '$3 == name && !found { print "0x" $1; found = 1 }'; }
text=$(symbol runtime.text)
etext=$(symbol runtime.etext)
test -n "$text" && test -n "$etext" || { echo "runtime.text or runtime.etext missing from $library"; exit 1; }

vex=$(
  { objdump -d -w --stop-address="$text" "$library"; objdump -d -w --start-address="$etext" "$library"; } |
    awk -F'\t' 'NF >= 3 && $2 ~ /^((26|2e|36|3e|64|65|67) )*(c4|c5|62) / { print }'
)
if [ -n "$vex" ]; then
  echo "$library needs AVX outside Go's text; build its C for baseline x86-64:"
  head -n 20 <<<"$vex"
  exit 1
fi

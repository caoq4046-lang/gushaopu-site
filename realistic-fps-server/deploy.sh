#!/bin/sh
set -e
BASE=https://raw.githubusercontent.com/caoq4046-lang/gushaopu-site/main
CB="?cb=$(date +%s)"
wget -q -O main.go "$BASE/realistic-fps-server/main.go$CB"
printf 'module realisticfps-server\n\ngo 1.25\n' > go.mod
mkdir -p web
for f in index.html index.js index.audio.worklet.js; do
  wget -q -O web/$f "$BASE/realistic-fps-web/$f$CB"
done
for f in index.png index.icon.png index.apple-touch-icon.png; do
  wget -q -O web/$f.b64 "$BASE/realistic-fps-web/$f.b64$CB"
  base64 -d web/$f.b64 > web/$f
  rm -f web/$f.b64
done
for n in 00 01 02 03; do
  wget -q -O web/index.pck.part$n.b64 "$BASE/realistic-fps-web/index.pck.part$n.b64$CB"
  base64 -d web/index.pck.part$n.b64 > web/index.pck.part$n
  rm -f web/index.pck.part$n.b64
done
cat web/index.pck.part00 web/index.pck.part01 web/index.pck.part02 web/index.pck.part03 > web/index.pck
rm -f web/index.pck.part00 web/index.pck.part01 web/index.pck.part02 web/index.pck.part03
for n in 01 02 03 04 05 06 07 08 09 10 11 12; do
  wget -q -O web/index.wasm.part$n.b64 "$BASE/realistic-fps-web/index.wasm.part$n.b64$CB"
  base64 -d web/index.wasm.part$n.b64 > web/index.wasm.part$n
  rm -f web/index.wasm.part$n.b64
done
cat web/index.wasm.part01 web/index.wasm.part02 web/index.wasm.part03 web/index.wasm.part04 web/index.wasm.part05 web/index.wasm.part06 web/index.wasm.part07 web/index.wasm.part08 web/index.wasm.part09 web/index.wasm.part10 web/index.wasm.part11 web/index.wasm.part12 > web/index.wasm
rm -f web/index.wasm.part01 web/index.wasm.part02 web/index.wasm.part03 web/index.wasm.part04 web/index.wasm.part05 web/index.wasm.part06 web/index.wasm.part07 web/index.wasm.part08 web/index.wasm.part09 web/index.wasm.part10 web/index.wasm.part11 web/index.wasm.part12
ls -la web/
md5sum web/index.pck web/index.html || true
exec go run .

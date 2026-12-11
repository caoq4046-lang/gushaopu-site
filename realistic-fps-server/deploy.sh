#!/bin/sh
set -e
BASE=https://raw.githubusercontent.com/caoq4046-lang/gushaopu-site/main
wget -q -O main.go $BASE/realistic-fps-server/main.go
printf 'module realisticfps-server\n\ngo 1.25\n' > go.mod
mkdir -p web
for f in index.html index.js index.audio.worklet.js; do
  wget -q -O web/$f $BASE/realistic-fps-web/$f
done
for f in index.pck index.png index.icon.png index.apple-touch-icon.png; do
  wget -q -O web/$f.b64 $BASE/realistic-fps-web/$f.b64
  base64 -d web/$f.b64 > web/$f
  rm -f web/$f.b64
done
for n in 1 2 3 4; do
  wget -q -O web/index.wasm.part$n.b64 $BASE/realistic-fps-web/index.wasm.part$n.b64
  base64 -d web/index.wasm.part$n.b64 > web/index.wasm.part$n
  rm -f web/index.wasm.part$n.b64
done
cat web/index.wasm.part1 web/index.wasm.part2 web/index.wasm.part3 web/index.wasm.part4 > web/index.wasm
rm -f web/index.wasm.part1 web/index.wasm.part2 web/index.wasm.part3 web/index.wasm.part4
ls -la web/
exec go run .

#!/bin/sh
set -e
CB=$(date +%s)
BASE="https://raw.githubusercontent.com/caoq4046-lang/gushaopu-site/main/chat-app-server"
mkdir -p web
wget -q -O main.go "$BASE/main.go?cb=$CB"
wget -q -O go.mod "$BASE/go.mod?cb=$CB"
wget -q -O web/index.html "$BASE/web/index.html?cb=$CB"
wget -q -O web/admin.html "$BASE/web/admin.html?cb=$CB"
ls -l main.go web/
md5sum main.go web/index.html web/admin.html
exec go run .

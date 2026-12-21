#!/usr/bin/env bash
# Collects the license files of every module linked into the binaries.
# usage: scripts/third-party-licenses.sh <new-directory>
set -euo pipefail

out=${1:?usage: third-party-licenses.sh <new-directory>}
mkdir "$out"
{
  echo "Mezzenger links these Go modules. The source of each one is at"
  echo "https://proxy.golang.org/<module>/@v/<version>.zip"
  echo
} > "$out/README.txt"

go list -tags sqlite_fts5 -deps -f '{{with .Module}}{{if not .Main}}{{$m := .}}{{with .Replace}}{{$m = .}}{{end}}{{$m.Path}} {{$m.Version}} {{.Dir}}{{end}}{{end}}' \
  ./cmd/mezzenger ./cmd/memory-reader | sort -u | while read -r path version dir; do
  mkdir -p "$out/$path"
  found=0
  for file in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
    [ -f "$file" ] || continue
    install -m 0644 "$file" "$out/$path/"
    found=1
  done
  if [ "$found" = 1 ]; then
    echo "$path $version" >> "$out/README.txt"
  else
    rmdir "$out/$path"
    echo "$path $version (no license file in the module)" >> "$out/README.txt"
  fi
done
install -m 0644 "$(go env GOROOT)/LICENSE" "$out/GO-LICENSE"

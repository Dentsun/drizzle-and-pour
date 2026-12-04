#!/usr/bin/env bash
# Usage: install-golangci-lint.sh <version without v> <bin dir>
# Installs the official release binary after checking it against the published checksums (ADR 0010).
set -euo pipefail

version=$1
bin=$2
exe=""
case "$(uname -s)" in
  Linux*) os=linux ext=tar.gz ;;
  Darwin*) os=darwin ext=tar.gz ;;
  MINGW* | MSYS* | CYGWIN*) os=windows ext=zip exe=.exe ;;
  *) echo "unsupported OS $(uname -s)" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) echo "unsupported CPU $(uname -m)" >&2; exit 1 ;;
esac

if "$bin/golangci-lint$exe" --version 2>/dev/null | grep -q "version $version "; then
  exit 0
fi

name=golangci-lint-$version-$os-$arch
base=https://github.com/golangci/golangci-lint/releases/download/v$version
tmp=$(mktemp -d)
trap 'rm -r "$tmp"' EXIT

curl -fsSL -o "$tmp/$name.$ext" "$base/$name.$ext"
curl -fsSL -o "$tmp/checksums.txt" "$base/golangci-lint-$version-checksums.txt"
(cd "$tmp" && grep " $name.$ext\$" checksums.txt | sha256sum -c -)

mkdir -p "$bin"
if [ "$ext" = zip ]; then unzip -q -o "$tmp/$name.$ext" -d "$tmp"; else tar -xzf "$tmp/$name.$ext" -C "$tmp"; fi
cp "$tmp/$name/golangci-lint$exe" "$bin/golangci-lint$exe"

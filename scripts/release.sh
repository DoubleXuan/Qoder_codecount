#!/usr/bin/env bash
# Build every distribution artifact from the same checkout before publishing.
set -euo pipefail
cd "$(dirname "$0")/.."
export COPYFILE_DISABLE=1
dest=${1:-dist}
stage=$(mktemp -d "${TMPDIR:-/tmp}/codecount-release.XXXXXXXX")
trap 'rm -rf "$stage"' EXIT
make build-release DIST_DIR="$stage"
(
  cd ide-extension
  ./node_modules/.bin/tsc -p .
  node --test ../tests/ide_events.cjs ../tests/dashboard.cjs
  vsce package --no-dependencies --allow-missing-repository -o "$stage/qoder-codecount-ide.vsix"
)
for kind in bundle client; do
  dir="$stage/qoder-codecount-$kind"
  mkdir -p "$dir/client" "$dir/ide-extension"
  cp "$stage"/qoder-codecount-{darwin-arm64,linux-amd64,linux-arm64,windows-amd64.exe} "$dir/client/"
  cp "$stage/qoder-codecount-ide.vsix" "$dir/ide-extension/"
  cp scripts/install-{linux.sh,windows.ps1} "$dir/"
  chmod 755 "$dir/install-linux.sh"
  if [[ $kind == bundle ]]; then
    mkdir "$dir/server"
    if [[ -f scripts/server.env ]]; then
      install -m 600 scripts/server.env "$dir/server.env"
    elif [[ -f "$dest/qoder-codecount-bundle/server.env" ]]; then
      echo "Existing bundle has server.env but scripts/server.env is missing. Use a fresh DIST_DIR or restore the local configuration." >&2
      exit 1
    fi
    cp "$stage"/qoder-codecount-server-* "$dir/server/"
    cp scripts/{start-server.sh,qoder-codecount-server.service} "$dir/"
    chmod 755 "$dir/start-server.sh"
    cp scripts/部署与安装说明.md "$dir/README.md"
  else
    cp scripts/客户端安装说明.md "$dir/README.md"
  fi
done
(
  cd "$stage"
  unzip -tq qoder-codecount-ide.vsix
  for name in qoder-codecount-{bundle,client}; do
    zip -Xqr "$name.zip" "$name"
    unzip -tq "$name.zip"
  done
  tar -czf qoder-codecount-bundle.tar.gz qoder-codecount-bundle
  tar -tzf qoder-codecount-bundle.tar.gz >/dev/null
  if [[ -f qoder-codecount-bundle/server.env ]]; then
    chmod 600 qoder-codecount-bundle.{zip,tar.gz}
  fi
  for file in qoder-codecount-*; do
    if [[ -f $file ]]; then shasum -a 256 "$file"; fi
  done > SHA256SUMS
)
mkdir -p "$dest"
cp -R "$stage"/qoder-codecount-* "$stage/SHA256SUMS" "$dest/"
if [[ -f scripts/server.env ]]; then
  chmod 600 "$dest"/qoder-codecount-bundle{.zip,.tar.gz,/server.env}
fi
(cd "$dest" && shasum -a 256 -c SHA256SUMS)

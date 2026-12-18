#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
OUT="$ROOT/dist"
mkdir -p "$OUT"

VERSION="${VERSION:-$(git -C "$ROOT" describe --tags --always --dirty 2>/dev/null || echo dev)}"
LDFLAGS="-s -w -X main.Version=$VERSION"

echo ">> building itgray-helper.exe (version=$VERSION)"
GOOS=windows GOARCH=amd64 go build -ldflags "$LDFLAGS" -o "$OUT/itgray-helper.exe" "$ROOT/cmd/itgray-helper"

echo ">> building itgray-cli.exe (version=$VERSION)"
GOOS=windows GOARCH=amd64 go build -ldflags "$LDFLAGS" -o "$OUT/itgray-cli.exe" "$ROOT/cmd/itgray-cli"

echo ">> copying wintun.dll"
cp "$ROOT/third_party/wintun/wintun.dll" "$OUT/wintun.dll"

# sing-box and xray-core are imported as Go modules (see go.mod / internal/core).
# Build their cmd packages for windows/amd64 so the Helper can spawn them
# from C:\Program Files\ITG Ray\ on the VM.
#
# sing-box upstream tag set + ldflags come from
#   $GOMODCACHE/github.com/sagernet/sing-box@vX/release/DEFAULT_BUILD_TAGS_WINDOWS
#   $GOMODCACHE/github.com/sagernet/sing-box@vX/release/LDFLAGS
# The -checklinkname=0 ldflag is required: sing-box uses //go:linkname to access
# internal Go runtime symbols, which Go 1.23+ rejects without that flag.
#
# xray-core upstream needs no tags: ./main blank-imports
# github.com/xtls/xray-core/main/distro/all which pulls in every feature.
#
# -mod=mod is needed because the cmd packages pull in transitive dependencies
# (e.g. maxminddb, wgctrl) that the rest of the module never imports, so a
# go-mod-tidy run can't keep them in go.sum.
SINGBOX_TAGS="with_gvisor,with_quic,with_dhcp,with_wireguard,with_utls,with_acme,with_clash_api,with_tailscale,with_ccm,with_ocm,with_naive_outbound,with_purego,badlinkname,tfogo_checklinkname0"
# Mirrors upstream release/LDFLAGS: sing-box 1.14 moved its GODEBUG defaults
# to runtime.godebugDefault (the old internal/godebug symbol is silently
# ignored by newer toolchains), and stamping constant.Version makes the engine
# log its real version instead of "unknown".
SINGBOX_VERSION="$(cd "$ROOT" && go list -m -f '{{.Version}}' github.com/sagernet/sing-box)"
SINGBOX_LDFLAGS="-s -w -buildid= -X 'github.com/sagernet/sing-box/constant.Version=${SINGBOX_VERSION#v}' -X runtime.godebugDefault=multipathtcp=0,tlssha1=1 -checklinkname=0"

echo ">> building sing-box.exe (tags=$SINGBOX_TAGS)"
(
cd "$ROOT"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
tun="$(go list -m -f '{{.Dir}}' github.com/sagernet/sing-tun)"
test -f "$tun/tun_windows.go"
mkdir "$work/src"
cp -R "$tun" "$work/sing-tun"
chmod -R u+w "$work/sing-tun"
printf '%s  %s\n' 6b0afb3a803508975dd9c97bc1d07c3e67f9bfcaba85f3227f3154a6d2e7fb2e "$work/sing-tun/tun_windows.go" | sha256sum -c -
patch -d "$work/sing-tun" -p1 --batch --fuzz=0 < "$ROOT/scripts/patches/sing-tun-windows.patch"
cp go.mod go.sum "$work/src/"
cd "$work/src"
go mod edit -replace=github.com/sagernet/sing-tun=../sing-tun
GOOS=windows GOARCH=amd64 go build -mod=mod -trimpath \
    -ldflags "$SINGBOX_LDFLAGS" \
    -tags "$SINGBOX_TAGS" \
    -o "$OUT/sing-box.exe" \
    github.com/sagernet/sing-box/cmd/sing-box
)

echo ">> building xray.exe"
GOOS=windows GOARCH=amd64 go build -mod=mod -trimpath \
    -ldflags "-s -w -buildid=" \
    -o "$OUT/xray.exe" \
    github.com/xtls/xray-core/main

echo "==> dist/"
ls -la "$OUT"

# ----- Electron NSIS installer -----
echo ">> cross-compiling itgray-bridge for Windows"
# Pass VERSION through — see the note in build-linux.sh: otherwise the bridge
# derives its own dirty describe string and ships "<tag>+dirty".
( cd "$ROOT/cmd/itgray-electron" && APP_VERSION="$VERSION" npm run build:bridge:win )

echo ">> building Electron bundle (main + preload + frontend)"
( cd "$ROOT/cmd/itgray-electron" && npm run build:main && npm run build:preload && npm run build:frontend )

echo ">> running electron-builder for Windows NSIS"
( cd "$ROOT/cmd/itgray-electron" && npx electron-builder --win )

INSTALLER=$(ls "$ROOT/cmd/itgray-electron/dist-installer/ITGRay-Setup-"*.exe 2>/dev/null | head -1)
if [[ -n "$INSTALLER" && -f "$INSTALLER" ]]; then
    echo ">> copying installer to dist/"
    cp "$INSTALLER" "$OUT/"
    echo "==> Electron installer:"
    ls -la "$OUT/ITGRay-Setup-"*.exe
else
    echo "warning: NSIS installer not found in dist-installer/" >&2
fi

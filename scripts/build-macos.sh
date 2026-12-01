#!/bin/bash
# 在 macOS 上构建墨雪飘影远程 macOS 控制端（需要 Xcode、Go、Flutter）。
# GitHub Actions（.github/workflows/macos.yml）就是跑这个脚本。
#
# 产物：dist/mxpy_rd_macos_universal_v<版本><SUFFIX>.dmg（M 芯片 + Intel 通用）
# 环境变量 SUFFIX：可选，测试包加后缀，例如 SUFFIX=-test1
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$PWD
VERSION=$(grep '^version:' app/pubspec.yaml | sed 's/version: *//; s/+.*//')
BUILD=$(grep '^version:' app/pubspec.yaml | sed 's/.*+//')
NAME="mxpy_rd_macos_universal_v${VERSION}${SUFFIX:-}"
echo "== 墨雪飘影远程 macOS v${VERSION}（${NAME}）"

# 1. Go 核心 -> Mxpyrdcore.framework（gomobile，静态框架，arm64 + x86_64）
MOBILE_VER=$(grep 'golang.org/x/mobile ' core/go.mod | awk '{print $2}')
export PATH="$PATH:$(go env GOPATH)/bin"
go install "golang.org/x/mobile/cmd/gomobile@${MOBILE_VER}" "golang.org/x/mobile/cmd/gobind@${MOBILE_VER}"
rm -rf build/core && mkdir -p build/core
(cd core && gomobile init && gomobile bind -target=macos -ldflags "-s -w" -trimpath \
  -o "$ROOT/build/core/Mxpyrdcore.xcframework" ./mobile)
SLICE=$(find build/core/Mxpyrdcore.xcframework -maxdepth 1 -type d -name 'macos-*' | head -1)
[ -n "$SLICE" ] || { echo "找不到 macOS 切片"; ls -R build/core; exit 1; }
rm -rf app/macos/Frameworks && mkdir -p app/macos/Frameworks
cp -R "$SLICE/Mxpyrdcore.framework" app/macos/Frameworks/
echo "Go 核心：$SLICE"

# 2. Flutter macOS 程序（Release 为通用二进制）
cd app
flutter pub get
flutter build macos --release --build-name "$VERSION" --build-number "$BUILD"
APP=build/macos/Build/Products/Release/mxpyrd.app
lipo -info "$APP/Contents/MacOS/mxpyrd"

# 3. 临时签名（ad-hoc，没有苹果开发者证书），打成 dmg
codesign --force --deep --sign - "$APP"
codesign --verify --deep --strict "$APP"
STAGE="$ROOT/build/dmg"
rm -rf "$STAGE" && mkdir -p "$STAGE"
cp -R "$APP" "$STAGE/墨雪飘影远程.app"
ln -s /Applications "$STAGE/Applications"
cp "$ROOT/使用说明.txt" "$STAGE/使用说明.txt"
mkdir -p "$ROOT/dist"
rm -f "$ROOT/dist/$NAME.dmg"
hdiutil create -volname "墨雪飘影远程" -srcfolder "$STAGE" -ov -format UDZO "$ROOT/dist/$NAME.dmg"
(cd "$ROOT/dist" && shasum -a 256 "$NAME.dmg" | tee "$NAME.dmg.sha256")
echo "== 完成：dist/$NAME.dmg"

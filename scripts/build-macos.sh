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

# 0. libopus（对方声音的 Opus 解码），静态库，arm64 + x86_64 通用
OPUS_VER=1.5.2
OPUS_SHA=65c1d2f78b9f2fb20082c38cbe47c951ad5839345876e46941612ee87f9a7ce1
if [ ! -f build/opus/lib/libopus.a ]; then
  rm -rf build/opus-src && mkdir -p build/opus-src
  curl -fsSL -o build/opus-src/opus.tar.gz "https://downloads.xiph.org/releases/opus/opus-${OPUS_VER}.tar.gz"
  echo "${OPUS_SHA}  build/opus-src/opus.tar.gz" | shasum -a 256 -c -
  tar xzf build/opus-src/opus.tar.gz -C build/opus-src
  cmake -S "build/opus-src/opus-${OPUS_VER}" -B build/opus-src/b -DCMAKE_BUILD_TYPE=Release \
    -DCMAKE_OSX_ARCHITECTURES="arm64;x86_64" -DCMAKE_OSX_DEPLOYMENT_TARGET=12.0 \
    -DCMAKE_INSTALL_PREFIX="$ROOT/build/opus" -DBUILD_SHARED_LIBS=OFF -DOPUS_BUILD_PROGRAMS=OFF \
    -DOPUS_BUILD_TESTING=OFF >/dev/null
  cmake --build build/opus-src/b -j "$(sysctl -n hw.ncpu)" >/dev/null
  cmake --install build/opus-src/b >/dev/null
fi
lipo -info build/opus/lib/libopus.a

# 1. Go 核心 -> Mxpyrdcore.framework（gomobile，静态框架，arm64 + x86_64）
MOBILE_VER=$(grep 'golang.org/x/mobile ' core/go.mod | awk '{print $2}')
export PATH="$PATH:$(go env GOPATH)/bin"
go install "golang.org/x/mobile/cmd/gomobile@${MOBILE_VER}" "golang.org/x/mobile/cmd/gobind@${MOBILE_VER}"
rm -rf build/core && mkdir -p build/core
(cd core && gomobile init && gomobile bind -target=macos -tags opus -ldflags "-s -w" -trimpath \
  -o "$ROOT/build/core/Mxpyrdcore.xcframework" ./mobile)
SLICE=$(find build/core/Mxpyrdcore.xcframework -maxdepth 1 -type d -name 'macos-*' | head -1)
[ -n "$SLICE" ] || { echo "找不到 macOS 切片"; ls -R build/core; exit 1; }
rm -rf app/macos/Frameworks && mkdir -p app/macos/Frameworks
cp -R "$SLICE/Mxpyrdcore.framework" app/macos/Frameworks/
# 静态框架里没有 libopus：把它并进框架的静态库，App 链接时才找得到 opus_* 符号
FW_BIN=$(readlink -f app/macos/Frameworks/Mxpyrdcore.framework/Mxpyrdcore)
libtool -static -o "$FW_BIN.merged" "$FW_BIN" build/opus/lib/libopus.a
mv "$FW_BIN.merged" "$FW_BIN"
lipo -info "$FW_BIN"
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

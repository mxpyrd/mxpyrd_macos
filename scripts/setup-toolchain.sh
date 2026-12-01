#!/bin/bash
# 安装 lan_rd_macos 云端开发环境：Go + Flutter（Linux）。
# 用于写代码、flutter analyze、go test；macOS 程序本身只能在 Mac 上编译
# （GitHub Actions 的 macOS 构建机跑 scripts/build-macos.sh）。
# 同时被 .ide/Dockerfile 内联使用（CNB 构建镜像时上下文为空，不能 COPY）。
set -euxo pipefail
export DEBIAN_FRONTEND=noninteractive
GO_VER=1.26.11
FLUTTER_VER=3.50.1

apt-get update
apt-get install -y --no-install-recommends ca-certificates curl git unzip xz-utils zip file \
  build-essential pkg-config clang cmake ninja-build libgtk-3-dev openssh-server
rm -rf /var/lib/apt/lists/*

# Go
if [ ! -x /usr/local/go/bin/go ]; then
  curl -fsSL https://golang.google.cn/dl/go${GO_VER}.linux-amd64.tar.gz | tar -C /usr/local -xz
fi
export PATH=/usr/local/go/bin:/root/go/bin:$PATH GOPROXY=https://goproxy.cn,direct

# Flutter（国内镜像）
export PUB_HOSTED_URL=https://pub.flutter-io.cn FLUTTER_STORAGE_BASE_URL=https://storage.flutter-io.cn
if [ ! -d /opt/flutter ]; then
  curl -fsSL https://storage.flutter-io.cn/flutter_infra_release/releases/stable/linux/flutter_linux_${FLUTTER_VER}-stable.tar.xz | tar -C /opt -xJ
fi
git config --global --add safe.directory /opt/flutter
export PATH=/opt/flutter/bin:$PATH
flutter config --no-analytics
flutter precache --no-android --no-ios

cat > /etc/profile.d/lanrd-macos.sh <<'EOT'
export PUB_HOSTED_URL=https://pub.flutter-io.cn FLUTTER_STORAGE_BASE_URL=https://storage.flutter-io.cn
export GOPROXY=https://goproxy.cn,direct
export PATH=/opt/flutter/bin:/usr/local/go/bin:/root/go/bin:$PATH
EOT
flutter --version
go version
echo TOOLCHAIN_OK

#!/usr/bin/env bash
set -e

# 构建策略：
#   - macOS: Wails 原生窗口（WKWebView），打包为 bin/AnyDevice.app。
#     必须是 .app 包：裸二进制没有 Info.plist，ATS 本地网络例外与麦克风
#     用途声明不会生效，窗口内 WebSocket/麦克风都会失败。
#   - Windows: Wails 原生窗口 exe（无控制台黑窗）+ Portable 浏览器壳回退版。
#   - macOS 架构可用环境变量选择：MAC_ARCH=arm64（默认）/ amd64 / universal。
# 前端产物嵌入 internal/web/dist，由 go:embed 打进二进制。
WAILS_TAGS="wails,desktop,production"
BUILD_TIME=$(date +%Y%m%d-%H%M)
# 版本号以 git tag 为唯一源（tag 即版本，无需改文件）；无 tag 时
# --always 退化为短 commit hash（可溯源），非 git 目录再退 0.0.0-dev。
# 注意不能写 `cmd || echo 兜底`：|| 作用于整个管道，sed 恒成功，
# 兜底永远不会触发（原实现的死代码）
VERSION=$(git describe --tags --always --dirty 2>/dev/null | sed 's/^v//')
[ -n "$VERSION" ] || VERSION="0.0.0-dev"
LDFLAGS_COMMON="-s -w -X any_device/internal/util.BuildTime=${BUILD_TIME} -X main.Version=${VERSION}"
# Wails v2.16 的 darwin 前端引用 UniformTypeIdentifiers framework，
# 需向外部链接器显式传递
MAC_EXTLD="-framework UniformTypeIdentifiers"

echo ">>> 正在构建前端 (Svelte + Vite, 产物嵌入 internal/web/dist)..."
# 统一走 build-frontend.sh：它做 --frozen-lockfile 安装 + svelte-check + 构建，
# 并断言 index.html 真的生成（dist 只有 .gitkeep 时 go build 照样成功，
# 缺陷只会在运行时表现为根路径 404 白屏）
./scripts/build-frontend.sh

# macOS 架构：arm64（默认，Apple Silicon 原生）/ amd64（Intel）/ universal（双架构通吃）
MAC_ARCH="${MAC_ARCH:-arm64}"
MAC_APP="bin/AnyDevice.app"
rm -rf "$MAC_APP"
mkdir -p "$MAC_APP/Contents/MacOS"
echo ">>> 正在编译 macOS 桌面版 (${MAC_ARCH}, Wails 原生窗口, 版本 ${VERSION}, 构建 ${BUILD_TIME})..."
if [ "$MAC_ARCH" = "universal" ]; then
    # Universal 2：分别构建两个架构再用 lipo 合并（libopus 各架构静态库按
    # GOARCH 由 cgo 指令自动选择，见 internal/audio/opus_encoder.go）
    for ARCH in arm64 amd64; do
        echo "    - 构建 ${ARCH}..."
        GOARCH="$ARCH" CGO_ENABLED=1 go build -tags "$WAILS_TAGS" \
            -ldflags "$LDFLAGS_COMMON -extldflags '$MAC_EXTLD'" \
            -o "bin/.any_device_${ARCH}" main.go
    done
    lipo -create -output "$MAC_APP/Contents/MacOS/any_device" \
        bin/.any_device_arm64 bin/.any_device_amd64
    rm -f bin/.any_device_arm64 bin/.any_device_amd64
    lipo -info "$MAC_APP/Contents/MacOS/any_device"
else
    GOARCH="$MAC_ARCH" CGO_ENABLED=1 go build -tags "$WAILS_TAGS" \
        -ldflags "$LDFLAGS_COMMON -extldflags '$MAC_EXTLD'" \
        -o "$MAC_APP/Contents/MacOS/any_device" main.go
fi
# Info.plist 由仓库根目录模板生成（注入版本号），再对整个 bundle 做 ad-hoc 签名
sed "s/__VERSION__/${VERSION}/g" Info.plist > "$MAC_APP/Contents/Info.plist"
# 静态链接的 libopus 为 BSD-3-Clause：二进制分发需随附许可文本（必须在签名前放入包内）
mkdir -p "$MAC_APP/Contents/Resources/third_party"
cp third_party/libopus/COPYING "$MAC_APP/Contents/Resources/third_party/libopus-COPYING"
# 应用图标 AppIcon.icns
if [ -f "build/AppIcon.icns" ]; then
    cp "build/AppIcon.icns" "$MAC_APP/Contents/Resources/AppIcon.icns"
fi
# ad-hoc 签名：失败必须立刻暴露。旧写法 >/dev/null 2>&1 || true 会把失败吞掉，
# 产出未签名/签名损坏的 .app，用户侧只剩 Gatekeeper 拦截或权限异常且无从排查
if ! codesign -s - -f "${MAC_APP}"; then
    echo "错误：ad-hoc 签名失败（codesign -s - -f ${MAC_APP}），已停止构建，请查看上方 codesign 输出定位原因" >&2
    exit 1
fi
# 签名后再独立验签：签名命令返回 0 不等于 bundle 完整（例如包内文件在签名后被改动）
if ! codesign --verify --strict "${MAC_APP}"; then
    echo "错误：ad-hoc 签名校验失败（codesign --verify --strict ${MAC_APP}）" >&2
    echo "提示：ad-hoc 签名失败可能意味着 bundle 内有不可签名的内容（如签名后被修改的文件或特殊权限文件），请检查 ${MAC_APP} 的内容与上方 codesign 输出" >&2
    exit 1
fi

if command -v x86_64-w64-mingw32-gcc >/dev/null 2>&1; then
    # Windows Wails 版（Wails 的 Windows 前端为纯 Go，音频包走 mingw cgo）
    echo ">>> 正在交叉编译 Windows Wails 桌面版 (x86_64, 无控制台窗口)..."
    CGO_ENABLED=1 CC=x86_64-w64-mingw32-gcc GOOS=windows GOARCH=amd64 \
        go build -tags "$WAILS_TAGS" -ldflags "$LDFLAGS_COMMON -H=windowsgui" -o bin/any_device_windows_amd64.exe main.go
    # Portable 回退版（浏览器 --app 独立窗口壳，控制台可见便于排查）
    echo ">>> 正在交叉编译 Windows Portable 版 (浏览器窗口回退)..."
    CGO_ENABLED=1 CC=x86_64-w64-mingw32-gcc GOOS=windows GOARCH=amd64 \
        go build -ldflags "$LDFLAGS_COMMON" -o bin/any_device_windows_portable.exe main.go
fi

echo ">>> 编译完成！产物位于 bin/ 目录："
ls -lh bin/

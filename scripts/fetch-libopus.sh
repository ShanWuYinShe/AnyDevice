#!/usr/bin/env bash
# 从 Homebrew 官方 bottle 提取 macOS 静态库 libopus.a（arm64 / amd64）。
#
# 为什么需要：仓库 vendored 的 macOS 静态库必须能由官方 bottle 逐字节重建，
# 否则「手工编译的不可复现产物」会悄悄混进发布包。两个架构都必须钉到具体的
# bottle 变体与 sha256，CI 每次重建并 cmp 比对。
#
# 用法：./scripts/fetch-libopus.sh <arm64|amd64> [输出目录]
#   输出目录默认 third_party/libopus/macos-<arch>；CI 传临时目录后自行 cmp。
#
# 升级 opus 版本时同步更新下面的 BOTTLE_SHA256（取自
# https://formulae.brew.sh/api/formula/opus.json 的 bottle.stable.files）以及
# third_party/libopus/SHA256SUMS。
set -euo pipefail

ARCH="${1:-}"
case "${ARCH}" in
  arm64)
    # Homebrew opus 1.6.1 arm64_sequoia bottle
    BOTTLE_SHA256="85d6f1e885117016478e468f92033f648d9bab05210708fe195cacefe5be8266"
    EXPECT_ARCH="arm64"
    ;;
  amd64)
    # Homebrew opus 1.6.1 sonoma bottle（x86_64）
    BOTTLE_SHA256="0849d017c155c55ea1fb01b6156ff5dc77f2a2d7fec84592a099c32f6db9eef1"
    EXPECT_ARCH="x86_64"
    ;;
  *)
    echo "用法: $0 <arm64|amd64> [输出目录]" >&2
    exit 1
    ;;
esac

OUT_DIR="${2:-third_party/libopus/macos-${ARCH}}"
BOTTLE_URL="https://ghcr.io/v2/homebrew/core/opus/blobs/sha256:${BOTTLE_SHA256}"
TOKEN_URL="https://ghcr.io/token?scope=repository:homebrew/core/opus:pull&service=ghcr.io"

TMP=$(mktemp -d)
trap 'rm -rf "${TMP}"' EXIT

echo ">>> 获取 GHCR 匿名 token..."
TOKEN=$(curl -fsSL --max-time 60 "${TOKEN_URL}" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
[ -n "${TOKEN}" ] || { echo "获取 token 失败" >&2; exit 1; }

echo ">>> 下载 opus 1.6.1 ${ARCH} bottle..."
curl -fsSL --max-time 300 -H "Authorization: Bearer ${TOKEN}" \
    -o "${TMP}/opus.tar.gz" "${BOTTLE_URL}"

echo ">>> 校验 bottle sha256..."
ACTUAL=$(shasum -a 256 "${TMP}/opus.tar.gz" | awk '{print $1}')
[ "${ACTUAL}" = "${BOTTLE_SHA256}" ] || {
    echo "sha256 不匹配：期望 ${BOTTLE_SHA256}，实得 ${ACTUAL}" >&2
    exit 1
}

echo ">>> 解包并提取 libopus.a..."
tar xzf "${TMP}/opus.tar.gz" -C "${TMP}"
LIB=$(find "${TMP}" -name 'libopus.a' -type f | head -1)
[ -n "${LIB}" ] || { echo "bottle 内未找到 libopus.a" >&2; exit 1; }

mkdir -p "${OUT_DIR}"
cp "${LIB}" "${OUT_DIR}/libopus.a"

echo ">>> 校验架构（应为 ${EXPECT_ARCH}）..."
lipo -info "${OUT_DIR}/libopus.a"
ARCHS=$(lipo -archs "${OUT_DIR}/libopus.a")
case "${ARCHS}" in
    *"${EXPECT_ARCH}"*) ;;
    *) echo "架构不符：${ARCHS}（期望 ${EXPECT_ARCH}）" >&2; exit 1 ;;
esac

echo ">>> 校验关键符号..."
# 先导出完整符号表再逐个匹配：直接 nm | grep -q 会因 grep 提前退出触发
# SIGPIPE，使 nm 输出被截断、后续符号误判为缺失
nm "${OUT_DIR}/libopus.a" > "${TMP}/symbols.txt" 2>/dev/null || true
for SYM in opus_encoder_create opus_encode_float opus_decoder_create opus_decode_float; do
    grep -qw "_${SYM}" "${TMP}/symbols.txt" || {
        echo "缺少符号：${SYM}" >&2
        exit 1
    }
done

echo "✅ ${OUT_DIR}/libopus.a 已就绪（${ARCH}，来自 opus 1.6.1 官方 bottle）"

#!/usr/bin/env bash
# 构建前端并断言产物确实落进 internal/web/dist。
#
# 为什么必须有断言：internal/web/embed.go 用 `//go:embed all:dist`，仓库里只提交
# 了 dist/.gitkeep 占位，所以「没构建前端」时 go build 依然成功——缺陷不会在编译
# 期暴露。运行时根路径会返回 200 + 一个只有 .gitkeep 链接的目录列表页（实测），
# 看起来「服务正常」却完全没有界面，比 404 更难发现。凡是 go build 要嵌入前端的路径
# （CI 各 job、release、scripts/build.sh、scripts/smoke.sh）都必须走本脚本。
#
# 用 --frozen-lockfile：锁文件必须与 package.json 一致，避免构建机解析到
# lockfile 之外的版本，导致同一 tag 产物不可复现。
set -euo pipefail

cd "$(dirname "$0")/.." || exit 1

echo ">>> 构建前端 (Svelte + Vite → internal/web/dist)..."
cd frontend
bun install --frozen-lockfile
# svelte-check 也放在这里：Windows/Linux 的 CI job 与 release 构建原先只 build
# 不 check，组件里的类型/引用错误要到运行时才暴露
bun run check
bun run build
cd ..

if [ ! -f internal/web/dist/index.html ]; then
  echo "::error::前端构建未产出 internal/web/dist/index.html——嵌入的 dist 仍是空的，根路径只会返回目录列表页" >&2
  exit 1
fi

echo "✅ 前端产物就绪: internal/web/dist/index.html"

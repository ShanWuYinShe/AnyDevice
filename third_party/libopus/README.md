# libopus（vendored 静态库）

跨平台构建用的 Opus 静态库，避免构建机与最终用户安装 Homebrew / 系统 opus 包。

| 路径 | 目标 | 来源 | 版本 |
| :--- | :--- | :--- | :--- |
| `include/opus/` | 共用头文件 | Xiph libopus | 与 win64 库配套（所用 API 自 1.0 起稳定） |
| `win64/libopus.a` | Windows x86_64 | mingw 交叉编译静态库 | — |
| `macos-arm64/libopus.a` | macOS arm64 | Homebrew opus 1.6.1 `arm64_sequoia` bottle 的 `lib/libopus.a`，由 `scripts/fetch-libopus.sh arm64` 提取（sha256 校验） | 1.6.1 |
| `macos-amd64/libopus.a` | macOS x86_64 | Homebrew opus 1.6.1 `sonoma` bottle 的 `lib/libopus.a`，由 `scripts/fetch-libopus.sh amd64` 提取（sha256 校验） | 1.6.1 |

三个 `.a` 的 sha256 记录在 `SHA256SUMS`，CI 与 release 都会校验；win64 来源不可重建，
靠这份指纹防止静默替换。

链接方式见 `internal/audio/opus_encoder.go` 的 cgo 指令：

- darwin/arm64：`-I${SRCDIR}/../../third_party/libopus/include -L${SRCDIR}/../../third_party/libopus/macos-arm64 -lopus`
- darwin/amd64：`-I${SRCDIR}/../../third_party/libopus/include -L${SRCDIR}/../../third_party/libopus/macos-amd64 -lopus`
- linux：`-I${SRCDIR}/../../third_party/libopus/include -Wl,-Bstatic -lopus -Wl,-Bdynamic`（静态链接系统库；不能用 GNU ld 的 `-l:libopus.a`，cgo 安全检查不接受 `-l` 后的 `:`）
- windows：`-I${SRCDIR}/../../third_party/libopus/include -L${SRCDIR}/../../third_party/libopus/win64 -lopus`

目录内只有 `.a`（无 `.dylib` / `.dll`），链接结果是静态的。验证方式：

```bash
otool -L bin/AnyDevice.app/Contents/MacOS/any_device | grep -i opus   # 应无输出
ldd dist/any_device-linux-amd64 | grep -i opus                       # 应无输出
nm bin/AnyDevice.app/Contents/MacOS/any_device | grep -c opus_decode_float  # >0
```

## 许可

libopus 为 BSD-3-Clause，见 `COPYING` / `AUTHORS`。二进制分发（.app / exe）需随附
许可文本：`scripts/build.sh` 会把 `COPYING` 放进
`AnyDevice.app/Contents/Resources/third_party/libopus-COPYING`（Windows 分发包同理应附上）。

## 更新

替换对应平台的 `libopus.a` 即可；头文件与库版本不一致时仅使用稳定的公开 API
（`opus_encoder_create/ctl/encode_float`、`opus_decoder_create/decode_float` 等）。

macOS 两个架构的库都必须来自 Homebrew 官方 bottle（保证版本与编译选项一致），
不要手工编译、也不要直接 `cp` 本机 brew 目录里的文件——那样的产物来源不可追溯，
CI 会因为对不上 bottle 而失败：

```bash
# 两个架构都用同一脚本从官方 bottle 提取（内含 bottle sha256 校验）
./scripts/fetch-libopus.sh arm64 third_party/libopus/macos-arm64
./scripts/fetch-libopus.sh amd64 third_party/libopus/macos-amd64
```

替换后同步更新 `SHA256SUMS`：

```bash
(cd third_party/libopus && shasum -a 256 macos-arm64/libopus.a macos-amd64/libopus.a win64/libopus.a > SHA256SUMS)
```

CI 的 macos job 会按架构重新提取并与仓库中的文件比对（arm64/amd64 两个都验），不一致即失败——
防止手工编译的不可复现产物混入仓库。升级 opus 版本时同步更新脚本里的
URL/sha256（取自 https://formulae.brew.sh/api/formula/opus.json 的
`bottle.stable.files`）。

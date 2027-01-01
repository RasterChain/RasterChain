# Building RasterChain

For the fastest setup, use the [prebuilt clients](README.md#choose-your-download). Building from source is for developers and operators who want to compile their own executable.

The build uses a separate Core-Geth source checkout, a pinned native dependency archive and a Go module cache. The build script applies a Go overlay to the state processor and fork choice. It leaves the Core-Geth checkout intact.

## Dependencies

- Go 1.26, Python 3.14, a C11 compiler, a C++14 compiler and an archive utility.
- [Core-Geth 1.13.0](https://gitlab.com/ethereumclassic/core-geth/-/commit/85093c8531f4a3028244e27f9f15a858737f7ab5) at commit `85093c8531f4a3028244e27f9f15a858737f7ab5`, checked out with LF line endings.
- [Native source archive](https://codeload.github.com/chfast/ethash/tar.gz/e3e002ecc25ca699349aa62fa38e7b7cc5f653af) with SHA-256 `a17db4e422a8ec6b64d5a665131f97d304481da29de44316359f20247fccebd6`.
- The GPU build for Linux links to the OpenCL loader. The Windows cross-build uses LLVM-MinGW UCRT, llvm-ar and llvm-dlltool. Runtime GPU support requires the vendor OpenCL driver.

## Build commands

Open a terminal in the RasterChain repository on a Linux x64 build host. Download the native archive from the link above and extract the pinned Core-Geth checkout into a separate folder. Keep the native archive compressed. For example, with the checkout and archive in your home directory, use the following paths. Adjust them to match your files.

```sh
CORE="$HOME/core-geth"
REFERENCE="$HOME/ethash.tar.gz"
CACHE="$(go env GOMODCACHE)"
```

Run the remaining commands in that same terminal. Set `CORE` to the absolute Core-Geth checkout path, `REFERENCE` to the archive path and `CACHE` to the Go module cache. Supply a populated cache using the pinned [module file](tools/launchcheck/desktop.mod) and [checksums](tools/launchcheck/desktop.sum). With a new cache, prepare the dependencies before the offline build.

```sh
ROOT="$PWD"
(cd "$CORE" && GOMODCACHE="$CACHE" go mod download -modfile="$ROOT/tools/launchcheck/desktop.mod")
python3.14 tools/launchcheck/client_build.py "$CORE" dist/server --reference "$REFERENCE" --module-cache "$CACHE" --target linux-amd64
python3.14 tools/launchcheck/client_build.py "$CORE" dist/linux --reference "$REFERENCE" --module-cache "$CACHE" --target linux-amd64 --gpu
```

For Windows x64, set `LLVM` to the bin directory of the Linux-hosted LLVM-MinGW toolchain. The compatibility header provides the case-sensitive spelling used by EVMC.

```sh
mkdir -p dist/include
printf '#include <windows.h>\n' > dist/include/Windows.h
export CC="$LLVM/x86_64-w64-mingw32-clang" CXX="$LLVM/x86_64-w64-mingw32-clang++"
export DLLTOOL="$LLVM/llvm-dlltool" AR="$LLVM/llvm-ar"
export CGO_CPPFLAGS="-I$PWD/dist/include" CGO_LDFLAGS="-O2 -g0 -static" SOURCE_DATE_EPOCH=0
python3.14 tools/launchcheck/client_build.py "$CORE" dist/windows --reference "$REFERENCE" --module-cache "$CACHE" --target windows-amd64 --gpu
```

The server build is in `dist/server`, the Linux GPU build in `dist/linux` and the Windows GPU build in `dist/windows`. The executables are `RasterChain` on Linux and `RasterChain.exe` on Windows. Each build embeds the network settings in [ops](ops/). The [upstream license files](licenses/) accompany distributions.

## Desktop-compatible release

Only use schema 1 when Mainnet 45780, the data directory format, Desktop launch flags, control pipe and optional reporting behavior remain compatible. Build all three clients from the same clean commit. Prepare the release in a new directory.

```sh
git archive --format=zip --output=dist/RasterChain-source.zip HEAD
python3.14 tools/launchcheck/package_release.py dist dist/RasterChain-source.zip dist/Upload
```

The manifest identifies the uncompressed Windows and Linux mining clients. SHA256SUMS covers the manifest and all four ZIPs. The Linux archive server is excluded from Desktop selection. Verify the tag matches the manifest version and the binary's `--version`. Attach all six files to a draft before publishing a stable immutable GitHub release. Confirm the official latest release API shows the expected tag, immutability and asset digests. Standalone clients remain manually managed.

"""Build the RasterChain executable from pinned source and cached dependencies."""
import argparse
from hashlib import sha256
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

from core_overlay import make_overlay

CONTROL = Path(__file__).resolve().parent
ROOT = CONTROL.parents[1]
CORE_GETH_COMMIT = "85093c8531f4a3028244e27f9f15a858737f7ab5"
CORE_GETH_MOD = "ed514ba171bbcf052302d17571ece8604629499fc483d628a0adbfaa3ece9419"
TARGETS = ("linux-amd64", "windows-amd64")


def stage_sources(directory, native, *, gpu, platform):
    desktop = ROOT / "desktop"
    excluded = "gpu_disabled.go" if gpu else "gpu.go"
    runtime = [path for path in sorted((desktop / "runtime").glob("*.go"))
               if not path.name.endswith("_test.go") and path.name != excluded]
    if not runtime:
        raise ValueError("missing RasterChain runtime sources")
    go_sources = runtime + [desktop / name for name in (
        "mainnet/opening.go", "raster_header.go", "asert.go",
    )] + [native / "engine.go"]
    native_files = ["raster.h", "librasterpow.a"]
    if gpu:
        go_sources.extend(desktop / name for name in ("devices.go", "rig.go"))
        go_sources.extend(native / name for name in ("opencl.go", "dataset.go"))
        native_files.append("worker.h")
    if gpu and platform == "windows":
        native_files.append("libOpenCL.a")
    for name in native_files:
        shutil.copyfile(native / name, directory / name)
    for name in ("genesis.json", "founder.json", "network.json"):
        shutil.copyfile(ROOT / "ops" / name, directory / name)
    filenames = [path.name for path in go_sources]
    if len(filenames) != len(set(filenames)):
        raise ValueError("duplicate RasterChain source filename")
    for path in go_sources:
        shutil.copyfile(path, directory / path.name)
    if gpu and platform == "windows":
        # Resolve the OpenCL import library after the static worker archive.
        adapter = directory / "engine.go"
        marker = '#include "raster.h"'
        text = adapter.read_text(encoding="utf8")
        if text.count(marker) != 1:
            raise ValueError("unexpected RasterPoW cgo adapter")
        adapter.write_text(text.replace(marker, "#cgo windows LDFLAGS: -L${SRCDIR} -lOpenCL\n" + marker),
                           encoding="utf8", newline="\n")
    return [directory / name for name in filenames]


def build(source, archive, cache, out, *, target, gpu):
    if not source.is_dir() or not archive.is_file() or not cache.is_dir():
        raise ValueError("supply a Core-Geth source directory, RasterPoW archive and Go module cache")
    if out.is_relative_to(source):
        raise ValueError("choose an output directory outside the Core-Geth source tree")
    if sha256((source / "go.mod").read_bytes()).hexdigest() != CORE_GETH_MOD:
        raise ValueError("expected unmodified Core-Geth source at " + CORE_GETH_COMMIT)
    platform, architecture = target.split("-")

    sys.path.insert(0, str(ROOT / "research/rasterpow"))
    from build import compile_library

    out.mkdir(parents=True, exist_ok=True)
    executable = out / ("RasterChain.exe" if platform == "windows" else "RasterChain")
    with tempfile.TemporaryDirectory(dir=out, prefix="rasterchain-build-") as scratch:
        work = Path(scratch)
        overlay = make_overlay(source, work / "overlay")
        native = work / "native"
        compile_library(archive, native, platform=platform, gpu=gpu)
        files = stage_sources(work, native, gpu=gpu, platform=platform)
        for name in ("desktop.mod", "desktop.sum"):
            shutil.copyfile(CONTROL / name, work / name)
        env = dict(os.environ, GOOS=platform, GOARCH=architecture, CGO_ENABLED="1", GOENV="off",
                   GOWORK="off", GOTOOLCHAIN="local", GOFLAGS="", GOPROXY="off", GONOPROXY="none",
                   GOSUMDB="off", GOMODCACHE=str(cache))
        if gpu and platform == "linux":
            # Go puts environment flags before the package's static archive.
            link = "-Wl,--push-state,--no-as-needed -l:libOpenCL.so.1 -Wl,--pop-state"
            env["CGO_LDFLAGS"] = (env.get("CGO_LDFLAGS", "") + " " + link).strip()
        ldflags = "-s -w -buildid="
        if platform == "windows":
            ldflags += " -extldflags=-Wl,--no-insert-timestamp"
        built = work / executable.name
        subprocess.run([
            "go", "build", "-p=2", "-mod=readonly", "-modfile=" + str(work / "desktop.mod"),
            "-overlay=" + str(overlay), "-buildvcs=false", "-trimpath", "-ldflags=" + ldflags,
            "-o", str(built), *map(str, files),
        ], cwd=source, env=env, check=True)
        os.replace(built, executable)
    return executable


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=Path, help="pinned Core-Geth source directory with LF line endings")
    parser.add_argument("output", type=Path, help="output directory for the executable")
    parser.add_argument("--reference", type=Path, required=True, help="pinned RasterPoW reference source archive")
    parser.add_argument("--module-cache", type=Path, required=True, help="populated Go module cache")
    parser.add_argument("--target", choices=TARGETS, required=True)
    parser.add_argument("--gpu", action="store_true", help="include OpenCL GPU support")
    args = parser.parse_args()
    print(build(args.source.resolve(), args.reference.resolve(), args.module_cache.resolve(),
                args.output.resolve(), target=args.target, gpu=args.gpu))

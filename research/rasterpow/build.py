"""Build the RasterPoW native static archive from checksum-pinned inputs."""
from hashlib import sha256
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile

SOURCE = Path(__file__).resolve().parent
REFERENCE = "e3e002ecc25ca699349aa62fa38e7b7cc5f653af"
SHA256 = "a17db4e422a8ec6b64d5a665131f97d304481da29de44316359f20247fccebd6"
KERNEL_SHA256 = "801c6fc8829454ee5d3808818cb346d588554cb0f515b966c57ac1f68047d912"
LIBRARY = "librasterpow.a"


def compile_library(archive, output, *, platform, gpu=False):
    if archive.stat().st_size > 5_000_000 or sha256(archive.read_bytes()).hexdigest() != SHA256:
        raise ValueError("unexpected RasterPoW reference archive")
    output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=output, prefix="native-") as temp:
        root = Path(temp)
        prefix = "ethash-" + REFERENCE + "/"
        with tarfile.open(archive) as tree:
            paths = [member for member in tree if member.isfile() and member.name.startswith(prefix)
                     and member.name[len(prefix):].startswith(("include/ethash/", "lib/support/",
                                                                "lib/ethash/", "lib/keccak/", "LICENSE"))]
            if len(paths) != 25:
                raise ValueError("unexpected RasterPoW reference archive members")
            tree.extractall(root, members=paths, filter="data")
        src = root / prefix.rstrip("/")
        common = ["-O2", "-fPIC", "-fvisibility=hidden", "-fno-strict-aliasing",
                  "-ffunction-sections", "-fdata-sections", "-Iinclude", "-I."]
        cc, cxx = os.environ.get("CC", "gcc"), os.environ.get("CXX", "g++")
        subprocess.run([cc, "-std=c11", *common, "-c", "lib/ethash/primes.c",
                        "lib/keccak/keccak.c", "lib/keccak/keccakf800.c"], cwd=src, check=True)
        subprocess.run([cxx, "-std=c++14", *common, "-c", "lib/ethash/ethash.cpp",
                        "lib/ethash/progpow.cpp"], cwd=src, check=True)
        subprocess.run([cxx, "-std=c++14", *common, "-fvisibility=default", "-Wall", "-Wextra",
                        "-c", str(SOURCE / "raster.cpp")], cwd=src, check=True)
        objects = ["raster.o", "progpow.o", "ethash.o", "primes.o", "keccak.o", "keccakf800.o"]
        if gpu:
            from program import schedule, source

            lane_schedule = schedule(0)
            templates = []
            for segments in range(8, 13):
                kernel = source(archive, 0, segments)
                if segments == 8 and sha256(kernel.encode()).hexdigest() != KERNEL_SHA256:
                    raise ValueError("unexpected period-zero kernel")
                if kernel.count(lane_schedule) != 1:
                    raise ValueError("expected exactly one lane schedule")
                templates.append('R"OPENCL(' + kernel.replace(lane_schedule, "/*PROGRAM*/") + ')OPENCL"')
            (src / "lanes.inc").write_text(",\n".join(templates), encoding="utf8", newline="\n")
            subprocess.run([cxx, "-std=c++14", *common, "-Wall", "-Wextra", "-c",
                            str(SOURCE / "worker.cpp")], cwd=src, check=True)
            objects.append("worker.o")
            if platform == "windows":
                subprocess.run([os.environ.get("DLLTOOL", "llvm-dlltool"), "-m", "i386:x86-64",
                                "-d", str(SOURCE / "OpenCL.def"), "-l", "libOpenCL.a"], cwd=src, check=True)
                os.replace(src / "libOpenCL.a", output / "libOpenCL.a")
        subprocess.run([os.environ.get("AR", "ar"), "rcsD", LIBRARY, *objects], cwd=src, check=True)
        os.replace(src / LIBRARY, output / LIBRARY)

    files = ["engine.go", "raster.h"]
    if gpu:
        files.extend(("opencl.go", "dataset.go", "worker.h"))
    for name in files:
        shutil.copyfile(SOURCE / name, output / name)

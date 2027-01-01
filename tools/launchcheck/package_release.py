"""Package the three CLI builds and identify the two Desktop-compatible executables."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import shutil
from zipfile import ZIP_DEFLATED, ZipFile

ROOT = Path(__file__).resolve().parents[2]
LICENSES = ("Core-Geth.COPYING", "Core-Geth.COPYING.LESSER", "Core-Geth.NOTICE", "ethash.LICENSE")


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def package(build, source, upload):
    main = "desktop/runtime/main.go"
    with ZipFile(source) as z:
        if z.testzip() is not None or z.read(main) != (ROOT / main).read_bytes():
            raise ValueError("Source archive does not match the client source")
    version, = re.findall(r'^const clientVersion = "(\d+\.\d+\.\d+)"$', (ROOT / main).read_text(), re.M)
    upload.mkdir(parents=True, exist_ok=False)
    shutil.copyfile(source, upload / "RasterChain-source.zip")
    platforms = {}
    for target, label in (("linux", "linux"), ("windows", "windows"), ("server", "archive-linux")):
        binary = build / target / ("RasterChain.exe" if target == "windows" else "RasterChain")
        size = binary.stat().st_size
        if not size or binary.is_symlink():
            raise ValueError(f"Invalid client {binary}")
        key = label + "-amd64"
        archive = upload / f"RasterChain-{key}.zip"
        with ZipFile(archive, "x", ZIP_DEFLATED, compresslevel=8) as z:
            z.write(binary, binary.name)
            z.write(ROOT / "README.md", "README.md")
            for name in LICENSES:
                z.write(ROOT / "licenses" / name, "licenses/" + name)
        with ZipFile(archive) as z:
            if z.testzip() is not None or len(z.infolist()) != 6:
                raise ValueError(f"Invalid archive {archive}")
            raw = digest(binary)
            with z.open(binary.name) as stream:
                if z.getinfo(binary.name).file_size != size or hashlib.file_digest(stream, "sha256").hexdigest() != raw:
                    raise ValueError(f"Client mismatch in {archive}")
        if target != "server":
            platforms[key] = {"bytes": size, "sha256": raw}
    manifest = {"schema": 1, "chainId": 45780, "version": version, "platforms": platforms}
    (upload / "RasterChain-desktop-v1.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="ascii", newline="\n")
    sums = "".join(f"{digest(p)}  {p.name}\n" for p in sorted(upload.iterdir()))
    (upload / "SHA256SUMS").write_text(sums, encoding="ascii", newline="\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for arg in ("build", "source", "upload"):
        parser.add_argument(arg, type=Path)
    args = parser.parse_args()
    package(args.build, args.source, args.upload)

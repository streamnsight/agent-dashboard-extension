# Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
# Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

"""Verify the VSIX produced on each desktop build host."""

import json
import os
from pathlib import Path
import re
import subprocess
import sys
from tempfile import TemporaryDirectory
from xml.etree import ElementTree
from zipfile import ZipFile


def output(*args):
    return subprocess.check_output(args, text=True, env={**os.environ, "LC_ALL": "C"})


def verify_runner(target, runner):
    if target.startswith("darwin-"):
        arch = {"darwin-arm64": "arm64", "darwin-x64": "x86_64"}[target]
        assert output("lipo", "-archs", runner).strip() == arch
        libraries = [line.split()[0] for line in output("otool", "-L", runner).splitlines()[1:]]
        assert libraries and all(lib.startswith(("/usr/lib/", "/System/Library/Frameworks/"))
                                 for lib in libraries), libraries
    elif target == "win32-x64":
        headers = output("objdump", "-f", "-p", runner)
        assert "file format pei-x86-64" in headers
        libraries = [lib.lower() for lib in re.findall(r"DLL Name:\s+(\S+)", headers)]
        system_dlls = {"advapi32.dll", "bcrypt.dll", "kernel32.dll", "msvcrt.dll",
                       "ntdll.dll", "ucrtbase.dll", "user32.dll", "ws2_32.dll"}
        assert libraries and all(lib in system_dlls or lib.startswith("api-ms-win-crt-")
                                 for lib in libraries), libraries
    else:
        headers = output("readelf", "-W", "-h", "-l", "-d", runner)
        assert re.search(r"Class:\s+ELF64", headers) and "Advanced Micro Devices X86-64" in headers
        assert not re.search(r"\bINTERP\b|\(NEEDED\)", headers), headers
        libraries = []
    print(f"{target} runtime dependencies: {', '.join(libraries) or 'statically linked'}")


def verify(target, filename):
    assert target in {"darwin-arm64", "darwin-x64", "win32-x64", "linux-x64"}, target
    root = Path(__file__).resolve().parents[1]
    source = json.loads((root / "package.json").read_text(encoding="utf-8"))
    executable = "agent-dashboard-runner.exe" if target == "win32-x64" else "agent-dashboard-runner"
    member = f"extension/dist/{executable}"
    with ZipFile(filename) as archive, TemporaryDirectory() as directory:
        manifest = json.loads(archive.read("extension/package.json"))
        vsix_manifest = ElementTree.fromstring(archive.read("extension.vsixmanifest"))
        identity = vsix_manifest.find(".//{*}Identity")
        for key, attribute in (("name", "Id"), ("publisher", "Publisher"), ("version", "Version")):
            assert source[key] == manifest[key] == identity.attrib[attribute], key
        assert identity.attrib["TargetPlatform"] == target, identity.attrib
        assert source["license"] == manifest["license"] == "UPL-1.0"
        assert vsix_manifest.findtext(".//{*}License") == "extension/LICENSE.txt"
        assert [name for name in archive.namelist() if name.startswith("extension/dist/")
                and not name.endswith("/")] == [member]
        for file in (manifest["main"].removeprefix("./"), "media/board.js"):
            assert f"extension/{file}" in archive.namelist(), file
        for file in ("LICENSE.txt", "THIRD_PARTY_NOTICES.txt", "licenses/mingw-w64.txt", "licenses/musl.txt"):
            assert archive.read(f"extension/{file}") == (root / file).read_bytes(), file
        print("Verified the bundled project license and third-party notices")
        runner = Path(directory) / executable
        runner.write_bytes(archive.read(member))
        runner.chmod(0o700)
        verify_runner(target, runner)
        assert output(runner, "--version").strip() == manifest["version"]
        print(f"Verified {manifest['publisher']}.{manifest['name']} {manifest['version']} ({target})")


if __name__ == "__main__":
    verify(*sys.argv[1:])

#!/usr/bin/env python3
"""Build, verify, extract, qualify, and stage immutable goplsd bundles.

Only the Python standard library is required. This program never downloads,
installs a user service, creates a Git tag, or publishes a release. Staging
only verifies an already qualified candidate and copies its public files.
"""

from __future__ import annotations

import argparse
from contextlib import contextmanager
from datetime import datetime, timezone
import hashlib
import json
import math
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import uuid
import zipfile

import check_gopls_fork as fork
from pe_signature import verify_signing_delta


ROOT = Path(__file__).resolve().parents[1]
TARGETS = {"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64"}
STANDALONE_TARGETS = {"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"}
HEX = re.compile(r"[0-9a-f]{64}\Z")
APPLE_TEAM_ID = "G663WAP3L2"
APPLE_IDENTITY = f"Developer ID Application: V-Media s.r.o. ({APPLE_TEAM_ID})"
UNSIGNED_SIGNING = {"status": "unsigned", "attestation": "none"}
WINDOWS_BINARIES = ("bin/goplsd.exe", "bin/gopls.exe")
DOWNLOAD_QUARANTINE = "com.apple.quarantine"
MAX_FILES = 64
MAX_FILE_BYTES = 256 * 1024 * 1024
MAX_TOTAL_BYTES = 512 * 1024 * 1024
USERDAEMON = "github.com/go-extras/goplsd/internal/userdaemon"
SERVICE = "github.com/go-extras/goplsd/internal/service"
PKG_CONFIG_TESTS = {
    "TestEngineCgoRevalidatesPkgConfigLauncher",
    "TestEngineCgoPkgConfigSearchByProfile",
    "TestEngineCgoPkgConfigRevalidatesSelectedFiles",
}
REQUIRED_TESTS = {
    "github.com/go-extras/goplsd/internal/supervisor": {"TestPrivateBackendIsolationLifecycle"},
    SERVICE: {"TestNativeSharedWorktrees", "TestNativeEditorIsolation", "TestNativeEditorSurvivesDiskIdleEviction", "TestNativeCrossProjectSearch"},
    "github.com/go-extras/goplsd/internal/cli": {"TestNativeCLIStdio"},
    USERDAEMON: {"TestNativeUserDaemonLifecycle", "TestNativeLifecycleRefusalAndRecovery"},
    "github.com/go-extras/goplsd/internal/project": {"TestRegistryMigrationAndCorruptionPreserveAcceptedBytes", "TestRegistryProcessCrashRecovery"},
}


def encoded(value):
    return (json.dumps(value, sort_keys=True, indent=2, ensure_ascii=True) + "\n").encode()


def digest(path):
    with Path(path).open("rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest() if hasattr(hashlib, "file_digest") else stream_digest(source)


def stream_digest(source):
    hasher = hashlib.sha256()
    while chunk := source.read(1024 * 1024):
        hasher.update(chunk)
    return hasher.hexdigest()


def read_json(path):
    if Path(path).stat().st_size > 4 * 1024 * 1024:
        raise ValueError(f"JSON evidence exceeds its size bound: {path}")
    return strict_json(Path(path).read_text(encoding="utf-8"))


def strict_json(data):
    def pairs(items):
        result = {}
        for key, value in items:
            if key in result:
                raise ValueError(f"Duplicate JSON field: {key}")
            result[key] = value
        return result

    def constant(value):
        raise ValueError(f"Non-finite JSON number: {value}")

    return json.loads(data, object_pairs_hook=pairs, parse_constant=constant)


def run(*args, cwd=ROOT, env=None):
    return subprocess.check_output(args, cwd=cwd, env=env, text=True).strip()


def portable_name(name):
    path = PurePosixPath(name)
    if not name or "\\" in name or ":" in name or path.is_absolute() or str(path) != name:
        raise ValueError(f"Unsafe archive path: {name!r}")
    if any(part in ("", ".", "..") or part.rstrip(" .") != part for part in path.parts):
        raise ValueError(f"Unsafe archive component: {name!r}")
    if any(not re.fullmatch(r"[A-Za-z0-9_.-]+", part) for part in path.parts):
        raise ValueError(f"Nonportable archive component: {name!r}")
    reserved = {"CON", "PRN", "AUX", "NUL", *(f"COM{i}" for i in range(1, 10)), *(f"LPT{i}" for i in range(1, 10))}
    if any(part.split(".")[0].upper() in reserved for part in path.parts):
        raise ValueError(f"Reserved archive component: {name!r}")
    return path


def validate_engine(manifest):
    """A standalone package contains only the broker and its embedded modules."""
    engine = manifest.get("engine")
    if (not isinstance(engine, dict) or set(engine) != {"kind", "modules"}
            or engine["kind"] != "embedded" or "backend" in manifest):
        raise ValueError("Invalid embedded engine identity")
    modules = engine["modules"]
    if (not isinstance(modules, dict) or set(modules) != {fork.FORK, fork.FORK_ROOT}
            or not fork.FORK_TAG.fullmatch(str(modules[fork.FORK]))
            or not fork.TOOLS_TAG.fullmatch(str(modules[fork.FORK_ROOT]))
            or modules[fork.FORK].rsplit(".", 1)[1] != modules[fork.FORK_ROOT].rsplit(".", 1)[1]):
        raise ValueError("Expected paired embedded engine fork versions")
    if "signing" not in manifest:
        raise ValueError("Missing embedded engine signing policy")
    if manifest.get("signing") != UNSIGNED_SIGNING and manifest.get("goos") != "darwin":
        raise ValueError("Only macOS supports signed embedded engine packages")
    if not reproduced_binaries(manifest) or manifest.get("protocols") != {"lsp": "3.17", "mcp": ["2025-11-25"]}:
        raise ValueError("Invalid embedded engine build or protocol contract")


def validate_manifest(manifest, *, engine=False):
    if not isinstance(manifest, dict):
        raise ValueError("Bundle manifest must be an object")
    if manifest.get("format") != (2 if engine else 1) or not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?", manifest.get("version", "")):
        raise ValueError("Unsupported bundle format or invalid release version")
    if not re.fullmatch(r"[0-9a-f]{40}", manifest.get("revision", "")):
        raise ValueError("Bundle has no immutable source revision")
    target = manifest.get("goos", "") + "/" + manifest.get("goarch", "")
    if target not in TARGETS:
        raise ValueError(f"Target has no required native release qualification: {target}")
    if engine:
        validate_engine(manifest)
    elif "engine" in manifest:
        raise ValueError("Native releases cannot use an engine manifest")
    signing = manifest.get("signing")
    if signing != UNSIGNED_SIGNING:
        validate_signing(manifest["goos"], signing)
        provenance = signing["unsigned"]
        if (not isinstance(provenance, dict) or set(provenance) != {"archive", "sha256", "manifestSHA256"}
                or "/" in str(portable_name(provenance.get("archive", "")))
                or not HEX.fullmatch(provenance.get("sha256", ""))
                or not HEX.fullmatch(provenance.get("manifestSHA256", ""))):
            raise ValueError("Signed bundle lacks immutable unsigned provenance")
        if not reproduced_binaries(manifest):
            raise ValueError("Signing bytes must not be claimed as reproducible")
    if not engine and manifest.get("protocols") != {"lsp": "3.17", "mcp": ["2025-11-25"], "privateBackend": "bearer-file-v1"}:
        raise ValueError("Unsupported release protocol contract")
    if not engine and (not isinstance(manifest.get("backend"), dict) or not isinstance(manifest["backend"].get("binarySHA256"), str)):
        raise ValueError("Bundle has no backend provenance")
    files = manifest.get("files")
    if not isinstance(files, dict) or not 1 <= len(files) < MAX_FILES:
        raise ValueError("Invalid file inventory")
    seen = set()
    total = 0
    for name, item in files.items():
        portable_name(name)
        if name.casefold() in seen or name.casefold() == "manifest.json":
            raise ValueError("Ambiguous manifest file inventory")
        seen.add(name.casefold())
        if not isinstance(item, dict) or set(item) != {"sha256", "size", "mode"}:
            raise ValueError(f"Invalid file record: {name}")
        if not isinstance(item["sha256"], str) or not HEX.fullmatch(item["sha256"]):
            raise ValueError(f"Invalid file digest: {name}")
        if type(item["size"]) is not int or not 0 <= item["size"] <= MAX_FILE_BYTES or item["mode"] not in (0o644, 0o755):
            raise ValueError(f"Invalid file size/mode: {name}")
        total += item["size"]
    if total > MAX_TOTAL_BYTES:
        raise ValueError("Bundle exceeds its expanded size bound")
    suffix = ".exe" if manifest["goos"] == "windows" else ""
    binaries = {f"bin/goplsd{suffix}"}
    required = {"LICENSE", "THIRD_PARTY_NOTICES.md", "licenses/DEPENDENCIES.txt", "README-install.md"}
    if not engine:
        binaries.add(f"bin/gopls{suffix}")
        required.update({f"bin/gopls{suffix}.manifest.json", "licenses/LICENSE.upstream"})
    required.update(binaries)
    if set(files) != required:
        raise ValueError("Bundle does not contain exactly the supported installation inventory")
    for binary in binaries:
        if files[binary]["mode"] != 0o755:
            raise ValueError("Bundle executable lacks executable mode")
    return manifest


def validate_signing(goos, signing):
    if not isinstance(signing, dict) or signing.get("attestation") != "none":
        raise ValueError("Unsupported signing policy")
    if goos == "darwin":
        if (set(signing) != {"status", "attestation", "teamID", "identity", "notarization", "unsigned"}
                or signing["status"] != "developer-id" or signing["teamID"] != APPLE_TEAM_ID
                or signing["identity"] != APPLE_IDENTITY or signing["notarization"] != "external-evidence-required"):
            raise ValueError("Unsupported signing policy or unexpected Apple publisher")
    elif goos == "windows":
        if (set(signing) != {"status", "attestation", "publisherSubject", "unsigned"}
                or signing["status"] != "authenticode" or not isinstance(signing["publisherSubject"], str)
                or not signing["publisherSubject"].strip()):
            raise ValueError("Unsupported Windows signing policy or missing publisher")
    else:
        raise ValueError("Unsupported signing platform")


def write_archive(destination, contents, manifest, timestamp):
    # ZIP metadata, ordering, file modes, compression level, and timestamps are
    # fixed. Reproducibility is checked in the same controlled Python runtime.
    instant = datetime.fromtimestamp(max(timestamp, 315532800), tz=timezone.utc)
    date = (instant.year, instant.month, instant.day, instant.hour, instant.minute, instant.second)
    with zipfile.ZipFile(destination, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=9) as archive:
        for name in sorted({*contents, "manifest.json"}):
            data = encoded(manifest) if name == "manifest.json" else contents[name]
            mode = 0o644 if name == "manifest.json" else manifest["files"][name]["mode"]
            info = zipfile.ZipInfo(name, date)
            info.create_system = 3
            info.external_attr = (stat.S_IFREG | mode) << 16
            info.compress_type = zipfile.ZIP_DEFLATED
            archive.writestr(info, data, compresslevel=9)


@contextmanager
def archive_snapshot(path, expected):
    # Copy untrusted input into an owned immutable snapshot while hashing it.
    # Replacing the input pathname during verification/extraction cannot change
    # the bytes subsequently extracted; oversized compressed files are bounded.
    if not HEX.fullmatch(expected):
        raise ValueError("Expected archive digest must be a complete SHA-256")
    with tempfile.TemporaryDirectory(prefix="goplsd-archive-") as temporary:
        snapshot = Path(temporary) / "archive.zip"
        hasher = hashlib.sha256()
        size = 0
        with Path(path).open("rb") as source, snapshot.open("xb") as target:
            while chunk := source.read(1024 * 1024):
                size += len(chunk)
                if size > MAX_TOTAL_BYTES:
                    raise ValueError("Compressed archive exceeds its size bound")
                hasher.update(chunk)
                target.write(chunk)
        if hasher.hexdigest() != expected:
            raise ValueError("Archive SHA-256 does not match the separately supplied expected digest")
        yield snapshot


def verify_archive(path, expected, *, engine=False):
    with archive_snapshot(path, expected) as snapshot:
        return verify_snapshot(snapshot, engine=engine)


def verify_snapshot(path, *, engine=False):
    with zipfile.ZipFile(path) as archive:
        entries = archive.infolist()
        if len(entries) > MAX_FILES or len({entry.filename.casefold() for entry in entries}) != len(entries):
            raise ValueError("Duplicate/ambiguous archive paths or too many entries")
        total = 0
        for entry in entries:
            portable_name(entry.filename)
            mode = entry.external_attr >> 16
            if not stat.S_ISREG(mode) or entry.flag_bits & 1 or entry.file_size > MAX_FILE_BYTES:
                raise ValueError(f"Only bounded regular unencrypted files are accepted: {entry.filename}")
            total += entry.file_size
        if total > MAX_TOTAL_BYTES or "manifest.json" not in archive.namelist() or archive.getinfo("manifest.json").file_size > 256 * 1024:
            raise ValueError("Archive inventory/manifest exceeds its bound")
        manifest = validate_manifest(strict_json(archive.read("manifest.json")), engine=engine)
        if set(archive.namelist()) != {*manifest["files"], "manifest.json"}:
            raise ValueError("Archive differs from manifest inventory")
        for name, item in manifest["files"].items():
            info = archive.getinfo(name)
            if info.file_size != item["size"] or stat.S_IMODE(info.external_attr >> 16) != item["mode"]:
                raise ValueError(f"Archive metadata mismatch: {name}")
            with archive.open(info) as stream:
                if stream_digest(stream) != item["sha256"]:
                    raise ValueError(f"Archive file digest mismatch: {name}")
        if engine:
            return manifest
        suffix = ".exe" if manifest["goos"] == "windows" else ""
        backend = strict_json(archive.read(f"bin/gopls{suffix}.manifest.json"))
        if backend != manifest["backend"] or backend["binarySHA256"] != manifest["files"][f"bin/gopls{suffix}"]["sha256"]:
            raise ValueError("Backend provenance does not describe the bundled executable")
    return manifest


def read_download_quarantine(path):
    # Python's os xattr API is Linux-only. Use macOS's native tool, separating
    # a confirmed absent attribute from permission, missing-file and read errors.
    path = str(Path(path).absolute())
    names = subprocess.run(["/usr/bin/xattr", path], check=True, capture_output=True,
                           text=True, timeout=10).stdout.splitlines()
    if DOWNLOAD_QUARANTINE not in names:
        return None
    value = subprocess.run(["/usr/bin/xattr", "-px", DOWNLOAD_QUARANTINE, path],
                           check=True, capture_output=True, text=True, timeout=10).stdout
    return bytes.fromhex(value)


def write_download_quarantine(path, value):
    subprocess.run(["/usr/bin/xattr", "-wx", DOWNLOAD_QUARANTINE, value.hex(), str(Path(path).absolute())],
                   check=True, capture_output=True, timeout=10)


def extract_archive(path, expected, destination, *, engine=False):
    # Validate every member before making any destination visible. Never use
    # extractall: links, absolute paths, aliases, and traversal are rejected.
    quarantine = read_download_quarantine(path) if sys.platform == "darwin" else None
    destination = Path(destination).absolute()
    if destination.exists() or destination.is_symlink():
        raise ValueError("Extraction destination already exists; select a new immutable directory")
    destination.parent.mkdir(parents=True, exist_ok=True)
    with archive_snapshot(path, expected) as snapshot:
        manifest = verify_snapshot(snapshot, engine=engine)
        staging = Path(tempfile.mkdtemp(prefix=".goplsd-extract-", dir=destination.parent))
        try:
            with zipfile.ZipFile(snapshot) as archive:
                for name in sorted(archive.namelist()):
                    target = staging.joinpath(*portable_name(name).parts)
                    target.parent.mkdir(parents=True, exist_ok=True)
                    with archive.open(name) as source, target.open("xb") as output:
                        shutil.copyfileobj(source, output, 1024 * 1024)
                    target.chmod(0o644 if name == "manifest.json" else manifest["files"][name]["mode"])
                    # Preserve downloaded-code policy when this extractor is
                    # used instead of Archive Utility. Do not silently remove
                    # quarantine by copying bytes into a fresh inode.
                    if quarantine is not None:
                        write_download_quarantine(target, quarantine)
            # mkdir is the exclusive ownership operation. A partial copy remains
            # private and is removed on error; existing destinations are untouched.
            destination.mkdir(mode=0o700)
            try:
                for item in staging.iterdir():
                    item.rename(destination / item.name)
            except BaseException:
                shutil.rmtree(destination)
                raise
        finally:
            shutil.rmtree(staging, ignore_errors=True)
    return manifest


def reproduced_binaries(manifest):
    expected = {"goplsd": True}
    if manifest.get("format") != 2:
        expected["backend"] = True
    if manifest["signing"] != UNSIGNED_SIGNING:
        expected["scope"] = "unsigned-input"
    return manifest.get("reproducible") == expected


def sibling(directory, name):
    if "/" in str(portable_name(name)):
        raise ValueError("Release evidence must reference a sibling file")
    return Path(directory) / name


def notarization_uuid(value):
    # Apple may use different letter case in the submit response and job log.
    # Compare parsed UUIDs, accepting only canonical 8-4-4-4-12 text, without
    # rewriting either retained response or its digest-bound log bytes.
    if not isinstance(value, str):
        raise ValueError("Apple notarization ID must be a canonical UUID")
    try:
        parsed = uuid.UUID(value)
    except ValueError as error:
        raise ValueError("Apple notarization ID must be a canonical UUID") from error
    if str(parsed) != value.lower():
        raise ValueError("Apple notarization ID must be a canonical UUID")
    return parsed


def verify_unsigned_origin(manifest, original):
    if (original["signing"] != UNSIGNED_SIGNING or original.get("dirty") is not False
            or not reproduced_binaries(original)
            or hashlib.sha256(encoded(original)).hexdigest() != manifest["signing"]["unsigned"]["manifestSHA256"]):
        raise ValueError("Signed archive does not reference a reproduced clean unsigned input")
    for key in set(original) | set(manifest):
        if key not in {"backend", "files", "signing", "reproducible"} and original.get(key) != manifest.get(key):
            raise ValueError("Signing changed the qualified source, target or build identity")
    suffix = ".exe" if manifest["goos"] == "windows" else ""
    daemon, executable = f"bin/goplsd{suffix}", f"bin/gopls{suffix}"
    replaced = {daemon}
    if original["format"] == 2:
        if "backend" in original or "backend" in manifest:
            raise ValueError("An engine package cannot gain a backend during signing")
    else:
        backend = dict(original["backend"], binarySHA256=manifest["files"][executable]["sha256"])
        if backend != manifest["backend"]:
            raise ValueError("Signing changed backend provenance beyond its signed binary digest")
        replaced.update({executable, executable + ".manifest.json"})
    if original["files"].keys() != manifest["files"].keys():
        raise ValueError("Signing changed the package inventory")
    for name in original["files"]:
        if name not in replaced and original["files"][name] != manifest["files"][name]:
            raise ValueError("Signing changed an unrelated payload file")


def macos_binaries(*, engine):
    return ("bin/goplsd",) if engine else ("bin/goplsd", "bin/gopls")


def verify_macos_evidence(directory, manifest, archive_name, checksum, evidence, *, engine=False):
    """Check retained unsigned input and native checks of the exact signed ZIP.

    The native job performs the cryptographic and Gatekeeper checks. This
    collector verifies their byte bindings; JSON alone is not a signature.
    """
    signing = manifest["signing"]
    if signing == UNSIGNED_SIGNING or manifest["goos"] != "darwin" or manifest["format"] != (2 if engine else 1):
        raise ValueError("macOS authentication evidence requires a signed macOS archive")
    provenance = signing["unsigned"]
    unsigned_path = sibling(directory, provenance["archive"])
    verify_unsigned_origin(manifest, verify_archive(unsigned_path, provenance["sha256"], engine=engine))
    if (not isinstance(evidence, dict) or evidence.get("format") != 1
            or evidence.get("archive") != archive_name or evidence.get("sha256") != checksum
            or evidence.get("target") != manifest["goos"] + "/" + manifest["goarch"]
            or evidence.get("teamID") != APPLE_TEAM_ID or evidence.get("identity") != APPLE_IDENTITY):
        raise ValueError("macOS authentication evidence does not identify this archive/publisher")
    notary = evidence.get("notarization", {})
    submission = notarization_uuid(notary.get("id", ""))
    if notary.get("status") != "Accepted":
        raise ValueError("macOS notarization did not finish with Accepted")
    log_path = sibling(directory, notary.get("log", ""))
    if digest(log_path) != notary.get("logSHA256"):
        raise ValueError("Notarization log digest mismatch")
    log = read_json(log_path)
    if (notarization_uuid(log.get("jobId", "")) != submission or log.get("status") != "Accepted"
            or log.get("sha256") != checksum or log.get("archiveFilename") != archive_name):
        raise ValueError("Apple notarization log does not describe the final signed ZIP")
    tickets = log.get("ticketContents", [])
    binaries = macos_binaries(engine=engine)
    for name in binaries:
        if not any(item.get("path", "").endswith("/" + name) for item in tickets):
            raise ValueError("Apple notarization log lacks a shipped executable")
    expected_checks = {
        name: {"sha256": manifest["files"][name]["sha256"], "publisherVerified": True,
               "notarizationVerified": True, "quarantineRetained": True, "executed": True}
        for name in binaries
    }
    if evidence.get("binaries") != expected_checks:
        if engine:
            raise ValueError("The signed broker alone requires native notarization/quarantine execution evidence")
        raise ValueError("Both signed executables require native notarization/quarantine execution evidence")
    return evidence


def verify_windows_evidence(directory, manifest, archive_name, checksum, evidence, publisher_subject):
    signing = manifest["signing"]
    if signing["status"] != "authenticode" or not publisher_subject or signing["publisherSubject"] != publisher_subject:
        raise ValueError("Windows qualification requires the independently configured Authenticode publisher")
    if (not isinstance(evidence, dict) or evidence.get("format") != 1 or evidence.get("target") != "windows/amd64"
            or evidence.get("archive") != archive_name or evidence.get("sha256") != checksum
            or evidence.get("publisherSubject") != publisher_subject):
        raise ValueError("Windows authentication evidence does not identify this archive/publisher")
    binaries = evidence.get("binaries")
    if not isinstance(binaries, dict) or set(binaries) != {Path(name).name for name in WINDOWS_BINARIES}:
        raise ValueError("Both Windows executables require native Authenticode evidence")
    for name in WINDOWS_BINARIES:
        result = binaries[Path(name).name]
        if (not isinstance(result, dict) or set(result) != {"sha256", "signerSHA256", "timestampSignerSHA256"}
                or result["sha256"] != manifest["files"][name]["sha256"]
                or any(not isinstance(value, str) or not HEX.fullmatch(value) for value in result.values())):
            raise ValueError("Windows authentication evidence must identify the exact executable and both certificates")
    provenance = signing["unsigned"]
    if provenance["archive"] != "unsigned-" + archive_name:
        raise ValueError("Windows signing must retain the matching unsigned reference archive")
    with archive_snapshot(sibling(directory, provenance["archive"]), provenance["sha256"]) as original:
        verify_unsigned_origin(manifest, verify_snapshot(original))
        with archive_snapshot(sibling(directory, archive_name), checksum) as signed:
            with zipfile.ZipFile(original) as unsigned_bundle, zipfile.ZipFile(signed) as signed_bundle:
                for name in WINDOWS_BINARIES:
                    verify_signing_delta(unsigned_bundle.read(name), signed_bundle.read(name))


def replacements_from_module(module):
    """Return the replacements of a `go mod edit -json` document.

    goplsd replaces gopls with its fork and pins golang.org/x/tools to the
    version the fork requires (scripts/check_gopls_fork.py checks both). A
    release may contain only these exact module versions, never a local
    directory.
    """
    replacements = {}
    for path, new in fork.replacements(module).items():
        if not new.get("Version"):
            raise ValueError(f"Release builds must not replace {path} with a local directory")
        replacements[path] = (new["Path"], new["Version"])
    return replacements


def declared_replacements(go, environment):
    return replacements_from_module(json.loads(run(go, "mod", "edit", "-json", str(ROOT / "go.mod"), env=environment)))


def linked_modules(output, allowed):
    """Parse `go version -m` output into (module, version) pairs.

    A replaced dependency resolves to its replacement, which must be the
    exact module version in allowed.
    """
    modules = []
    for line in output.splitlines():
        fields = line.split()
        if not fields:
            continue
        if fields[0] == "dep":
            modules.append((fields[1], fields[2]))
        elif fields[0] == "=>":
            if not modules:
                raise ValueError("Replacement without a dependency")
            module = modules[-1][0]
            if module not in allowed:
                raise ValueError(f"Release dependencies must not contain undeclared replacements: {module}")
            if tuple(fields[1:3]) != allowed[module]:
                raise ValueError(f"Replacement of {module} is {' '.join(fields[1:3])}, want {' '.join(allowed[module])}")
            modules[-1] = allowed[module]
    return modules


def dependency_notices(go, binaries, environment):
    modules = set()
    allowed = declared_replacements(go, environment)
    for binary in binaries:
        modules.update(linked_modules(run(go, "version", "-m", str(binary), env=environment), allowed))
    paths = json.loads(run(go, "env", "-json", "GOMODCACHE", "GOROOT", env=environment))
    chunks = ["Go standard library\n" + (Path(paths["GOROOT"]) / "LICENSE").read_text(encoding="utf-8")]
    for module, version in sorted(modules):
        # Go's module cache escapes uppercase characters as !lowercase.
        escaped = "".join("!" + char.lower() if char.isupper() else char for char in module + "@" + version)
        directory = Path(paths["GOMODCACHE"]) / escaped
        notices = sorted(path for path in directory.iterdir() if path.is_file() and re.match(r"^(LICENSE|LICENCE|COPYING|NOTICE)(?:$|[.-])", path.name, re.IGNORECASE))
        if not notices or not any(re.match(r"^(LICENSE|LICENCE|COPYING)", path.name, re.IGNORECASE) for path in notices):
            raise ValueError(f"Dependency license is absent from the prepared module cache: {module}@{version}")
        for notice in notices:
            if notice.stat().st_size > 1024 * 1024:
                raise ValueError(f"Dependency notice exceeds its bound: {module}/{notice.name}")
            chunks.append(f"{module}@{version} — {notice.name}\n" + notice.read_text(encoding="utf-8"))
    return ("\n\n" + ("\n\n" + "=" * 72 + "\n\n").join(chunks) + "\n").encode()


def verified_backend(args):
    backend_path = Path(args.backend).resolve(strict=True)
    backend = read_json(str(backend_path) + ".manifest.json")
    if backend.get("binarySHA256") != digest(backend_path):
        raise ValueError("Backend binary does not match its provenance manifest")
    # Import the build pin without executing the build command.
    import importlib.util
    spec = importlib.util.spec_from_file_location("private_builder", ROOT / "scripts/build-backend.py")
    private = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(private)
    if (backend.get("format"), backend.get("variant"), backend.get("upstreamVersion"), backend.get("upstreamRevision"), backend.get("upstreamModuleSum"), backend.get("patchSHA256")) != (1, private.VARIANT, private.VERSION, private.REVISION, private.MODULE_SUM, private.PATCH_SUM):
        raise ValueError("Backend provenance does not match the qualified source/patch pins")
    backend_reproduced = False
    if args.backend_rebuild:
        rebuilt = Path(args.backend_rebuild).resolve(strict=True)
        if rebuilt == backend_path or digest(rebuilt) != digest(backend_path) or read_json(str(rebuilt) + ".manifest.json") != backend:
            raise ValueError("Independent backend rebuild differs from selected binary/provenance")
        backend_reproduced = True
    return backend_path, backend, backend_reproduced


def embedded_modules(go, binary, environment):
    allowed = declared_replacements(go, environment)
    modules = linked_modules(run(go, "version", "-m", str(binary), env=environment), allowed)
    selected = {name: version for name, version in modules if name in (fork.FORK, fork.FORK_ROOT)}
    for upstream, module in ((fork.UPSTREAM, fork.FORK), (fork.TOOLS, fork.FORK_ROOT)):
        if module not in selected or allowed.get(upstream) != (module, selected[module]):
            raise ValueError(f"Broker lacks the declared engine module for {upstream}")
    return selected


def build_bundle(args):
    go = shutil.which(os.environ.get("GO", "go"))
    if not go:
        raise ValueError("Selected Go executable is unavailable")
    environment = dict(os.environ, CGO_ENABLED="0", GOTOOLCHAIN="local", GOWORK="off", GOFLAGS="-mod=readonly")
    identity = json.loads(run(go, "env", "-json", "GOOS", "GOARCH", "GOVERSION", env=environment))
    revision = run("git", "rev-parse", "HEAD")
    timestamp = int(run("git", "show", "-s", "--format=%ct", "HEAD"))
    dirty = bool(run("git", "status", "--porcelain", "--untracked-files=normal"))
    if dirty and not args.allow_dirty:
        raise ValueError("Release builds require a clean source tree (development smoke may use --allow-dirty)")
    if args.engine:
        if args.backend_rebuild:
            raise ValueError("--backend-rebuild requires --backend")
    else:
        backend_path, backend, backend_reproduced = verified_backend(args)
    suffix = ".exe" if identity["GOOS"] == "windows" else ""
    source_date = datetime.fromtimestamp(timestamp, tz=timezone.utc).isoformat().replace("+00:00", "Z")
    linker = " ".join(f"-X github.com/go-extras/goplsd/internal/version.{key}={value}" for key, value in (("version", args.version), ("commit", revision), ("date", source_date)))
    with tempfile.TemporaryDirectory(prefix="goplsd-package-") as temporary:
        binary = Path(temporary) / f"goplsd{suffix}"
        second = Path(temporary) / f"goplsd-rebuild{suffix}"
        for output in (binary, second):
            subprocess.run([go, "build", "-trimpath", "-buildvcs=false", "-ldflags", linker, "-o", str(output), "./cmd/goplsd"], cwd=ROOT, env=environment, check=True)
        if digest(binary) != digest(second):
            raise ValueError("Identical-input goplsd rebuild has a different digest")
        contents = {
            f"bin/goplsd{suffix}": binary.read_bytes(),
            "LICENSE": (ROOT / "LICENSE").read_bytes(),
            "THIRD_PARTY_NOTICES.md": (ROOT / "THIRD_PARTY_NOTICES.md").read_bytes(),
        }
        manifest = {
            "format": 2 if args.engine else 1, "version": args.version, "revision": revision,
            "sourceDate": source_date, "dirty": dirty, "goVersion": identity["GOVERSION"],
            "goos": identity["GOOS"], "goarch": identity["GOARCH"],
            "protocols": {"lsp": "3.17", "mcp": ["2025-11-25"]},
            "signing": dict(UNSIGNED_SIGNING), "reproducible": {"goplsd": True},
        }
        binaries = [binary]
        if args.engine:
            manifest["engine"] = {"kind": "embedded", "modules": embedded_modules(go, binary, environment)}
            contents["README-install.md"] = (ROOT / "docs/engine-install.md").read_bytes()
        else:
            binaries.append(backend_path)
            manifest["backend"] = backend
            manifest["protocols"]["privateBackend"] = "bearer-file-v1"
            manifest["reproducible"]["backend"] = backend_reproduced
            contents[f"bin/gopls{suffix}"] = backend_path.read_bytes()
            contents[f"bin/gopls{suffix}.manifest.json"] = encoded(backend)
            contents["licenses/LICENSE.upstream"] = (backend_path.parent / "LICENSE.upstream").read_bytes()
            contents["README-install.md"] = (ROOT / "docs/install.md").read_bytes()
        contents["licenses/DEPENDENCIES.txt"] = dependency_notices(go, binaries, environment)
        manifest["files"] = {name: {"sha256": hashlib.sha256(data).hexdigest(), "size": len(data),
                                    "mode": 0o755 if name.startswith("bin/") and not name.endswith(".json") else 0o644}
                             for name, data in contents.items()}
        validate_manifest(manifest, engine=args.engine)
        output = Path(args.output).absolute()
        output.mkdir(parents=True, exist_ok=True)
        package = "goplsd-engine" if args.engine else "goplsd"
        name = f"{package}_{args.version}_{identity['GOOS']}_{identity['GOARCH']}.zip"
        archive = output / name
        if archive.exists():
            raise ValueError("Refusing to overwrite an immutable package")
        staged = Path(temporary) / name
        repeated = Path(temporary) / "repeated.zip"
        write_archive(staged, contents, manifest, timestamp)
        write_archive(repeated, contents, manifest, timestamp)
        checksum = digest(staged)
        if checksum != digest(repeated):
            raise ValueError("Archive reproduction failed")
        verify_archive(staged, checksum, engine=args.engine)
        with archive.open("xb") as destination, staged.open("rb") as source:
            shutil.copyfileobj(source, destination)
        archive.with_suffix(".manifest.json").write_bytes(encoded(manifest))
        archive.with_suffix(".sha256").write_text(f"{checksum}  {archive.name}\n", encoding="utf-8")
        print(json.dumps({"archive": str(archive), "sha256": checksum, "target": identity["GOOS"] + "/" + identity["GOARCH"]}))


def test_outcomes(paths, *, require_userdaemon=False):
    """Map (package, test) to its pass, fail and skip actions in Go JSON logs."""
    results = {}
    failures = []
    for path in paths:
        with Path(path).open(encoding="utf-8") as source:
            for line in source:
                event = strict_json(line)
                action = event.get("Action")
                key = (event.get("Package"), event.get("Test"))
                if require_userdaemon and key[0] == USERDAEMON and (USERDAEMON, None) in results:
                    raise ValueError("Unexpected userdaemon event after its package result")
                if action in {"pass", "fail", "skip"}:
                    if action == "fail":
                        failures.append(key)
                    results.setdefault(key, []).append(action)
    if require_userdaemon and results.get((USERDAEMON, None)) != ["pass"]:
        raise ValueError("Missing or unsuccessful userdaemon package result")
    return results, failures


def test_evidence(paths, *, target, require_soak=False):
    results, failures = test_outcomes(paths, require_userdaemon=True)
    missing = []
    required = {package: set(names) for package, names in REQUIRED_TESTS.items()}
    if target in STANDALONE_TARGETS:
        required[SERVICE].update(PKG_CONFIG_TESTS)
    if require_soak:
        required[SERVICE].add("TestNativeSoak")
    for package, names in required.items():
        for name in names:
            outcomes = results.get((package, name), [])
            if not outcomes or any(outcome != "pass" for outcome in outcomes):
                missing.append(package + "/" + name)
    if failures or missing:
        raise ValueError(f"Native qualification contains failed or missing/skipped mandatory tests: failed={failures}, missing={missing}")
    return {package + "/" + name: "pass" for package, names in required.items() for name in names}


# The upgrade from the pinned previous release is required only where that
# release published a package whose digest is pinned; see previous_release.py.
PREVIOUS_RELEASE_TEST = (USERDAEMON, "TestNativePreviousReleaseUpgrade")
PREVIOUS_RELEASE_FIELDS = {"format", "target", "version", "revision", "archive", "sha256", "reason", "verdict"}
PREVIOUS_RELEASE_RECORD = "research/qualification/previous-release.json"


def pinned_previous_releases(revision):
    """Return each target's verdict from the record committed at revision.

    release.yml checks out the default branch, which may pin a newer previous
    release than the qualified revision did, so collection reads the record
    from the qualified revision instead of the working tree.
    """
    if not re.fullmatch(r"[0-9a-f]{40}", revision):
        raise ValueError("The pinned previous release is read from a complete source revision")
    shown = subprocess.run(["git", "-C", str(ROOT), "show", f"{revision}:{PREVIOUS_RELEASE_RECORD}"], capture_output=True, check=False)
    if shown.returncode != 0:
        raise ValueError(f"The previous-release record is not readable at {revision}: {shown.stderr.decode(errors='replace').strip()}")
    # previous_release imports this module, so it is loaded only here.
    import previous_release
    record = previous_release.validate(strict_json(shown.stdout.decode("utf-8")))
    return {target: previous_release.verdict(record, target) for target in previous_release.target_names()}


def previous_release_evidence(path, target, results, pinned=None, *, test=PREVIOUS_RELEASE_TEST):
    """Bind one target's previous-release verdict to its upgrade test outcome.

    A ready verdict counts only when the upgrade test passed. A blocked or not
    applicable verdict is recorded with its reason, and the test must have
    skipped: it received the verdict instead of a package. pinned, when given,
    is the verdict the committed record produces for the target.
    """
    selected = read_json(path)
    if not isinstance(selected, dict) or selected.get("format") != 1 or selected.get("target") != target.replace("/", "-"):
        raise ValueError("Previous-release verdict does not describe this target")
    kind = selected.get("verdict")
    if set(selected) != PREVIOUS_RELEASE_FIELDS | ({"url", "goplsd", "backend"} if kind == "ready" else set()):
        raise ValueError("Previous-release verdict has unexpected fields")
    if pinned is not None and any(selected.get(key) != value for key, value in pinned.items()):
        raise ValueError("Previous-release verdict differs from the pinned previous release")
    if kind == "ready":
        if not isinstance(selected["sha256"], str) or not HEX.fullmatch(selected["sha256"]) or selected["reason"] is not None:
            raise ValueError("A ready previous release needs a pinned digest and no reason")
        expected = "pass"
    elif kind in {"blocked", "not_applicable"}:
        if not isinstance(selected["reason"], str) or not selected["reason"].strip():
            raise ValueError("A previous-release upgrade that did not run must give its reason")
        expected = "skip"
    else:
        raise ValueError("Unknown previous-release verdict")
    outcomes = results.get(test, [])
    if outcomes != [expected]:
        raise ValueError(f"A {kind} previous release requires the upgrade test to {expected}, not {outcomes or 'be missing'}")
    return {"file": Path(path).name, "sha256": digest(path), "version": selected["version"], "verdict": kind, "reason": selected["reason"], "test": expected}


def validate_soak(soak):
    if not isinstance(soak, dict):
        raise ValueError("Soak report must be an object")
    duration = soak.get("durationSeconds", 0)
    if soak.get("format") != 1 or type(soak.get("seed")) is not int or type(duration) not in (int, float) or not math.isfinite(duration) or duration < 900:
        raise ValueError("Soak must record a seed and at least 900 seconds of actual execution")
    if soak.get("failures") != [] or soak.get("cleanup") is not True:
        raise ValueError("Soak contains failures or lacks confirmed cleanup")
    if not isinstance(soak.get("samples"), list) or len(soak["samples"]) < 2 or not isinstance(soak.get("workload"), dict) or not soak["workload"]:
        raise ValueError("Soak lacks resource samples or workload evidence")
    return soak


def native_smoke_specs(host):
    from acceptance_smoke import SMOKE

    stem = "semantic-smoke-" + host.replace("/", "-")
    specs = {stem + ".json": ("linux/amd64", tuple(SMOKE))}
    if host == "windows/amd64":
        specs[stem + "-windows-analysis.json"] = ("windows/amd64", ("tailscale",))
    return specs


def verify_smoke_cell(cell, corpus, target, manifest, fixture, catalog, queries):
    # catalog is the digest of this corpus's own query catalog entry.
    from acceptance_navigation import verify_mcp_catalog
    from acceptance_smoke import SMOKE, assert_scope

    host = manifest["goos"] + "/" + manifest["goarch"]
    suffix = ".exe" if manifest["goos"] == "windows" else ""
    native, candidate = cell["oracle"], cell["candidate"]
    tools = native["tools"]
    _, query = SMOKE[corpus]
    operations = queries[corpus][query]
    answers = native["answers"]
    checkout = native["checkouts"]["source"]
    scope = candidate["context"]["scope"]
    oracle_bytes = encoded(native)
    if suffix:
        # The oracle writes JSON with the host's native newline convention.
        oracle_bytes = oracle_bytes.replace(b"\n", b"\r\n")
    if (candidate["candidateSHA256"] != manifest["files"][f"bin/goplsd{suffix}"]["sha256"]
            or tools["backendSHA256"] != manifest["backend"]["binarySHA256"]
            or tools["backendManifestSHA256"] != manifest["files"][f"bin/gopls{suffix}.manifest.json"]["sha256"]
            or tools["goVersion"] != f"go version {manifest['goVersion']} {host}" or not HEX.fullmatch(tools["sdkSHA256"])):
        raise ValueError(f"{corpus} smoke tools differ from the qualified package")
    if (native["analysisTarget"] != target or candidate["analysisTarget"] != target or native["indexTests"] is not True
            or scope["goos"] + "/" + scope["goarch"] != target or scope["tests"] is not True or scope["cgoEnabled"] is not False
            or scope["savedFiles"] is not True or scope["mainModules"] != 1 or candidate["context"]["engine"] != "shared-index"):
        raise ValueError(f"{corpus} smoke used a different analysis profile")
    if (cell["status"] != "PASS" or native["status"] != "PASS" or candidate["status"] != "PASS"
            or native["corpus"] != corpus or candidate["corpus"] != corpus
            or native["sourceRevision"] != fixture["revision"] or native["queryCatalogSHA256"] != catalog
            or native["queries"] != [query] or set(answers) != {query} or set(answers[query]) != operations
            or not answers[query]["definition"] or candidate["answers"] != answers or candidate["differences"] != {}
            or candidate["check"] != "navigation" or candidate["frontend"] != "indexed" or candidate["refusals"] != {}
            or not HEX.fullmatch(native["scopeSHA256"]) or candidate["scopeSHA256"] != native["scopeSHA256"]
            or candidate["nativeOracleSHA256"] != hashlib.sha256(oracle_bytes).hexdigest()
            or checkout != candidate["checkout"] or checkout["beforeSHA256"] != checkout["afterSHA256"]
            or not HEX.fullmatch(checkout["beforeSHA256"])):
        raise ValueError(f"{corpus} lacks matching pinned oracle and replay evidence")
    verify_mcp_catalog({"tools": candidate.get("toolCatalog")}, {}, "indexed")
    assert_scope(corpus, target, native)
    return tools["sdkSHA256"]


def native_smoke_evidence(directory, manifest, archive_sha):
    from scale import manifest_entry_digests
    from shared_index_oracle import ACCEPTANCE_QUERIES, ACCEPTANCE_SOURCES

    host = manifest["goos"] + "/" + manifest["goarch"]
    fixtures = {fixture["id"]: fixture for fixture in read_json(ACCEPTANCE_SOURCES)["corpora"]}
    catalogs = manifest_entry_digests(ACCEPTANCE_QUERIES)
    queries = {corpus: {item["id"]: set(item["operations"]) for item in fixture["queries"]}
               for corpus, fixture in read_json(ACCEPTANCE_QUERIES)["corpora"].items()}
    records, sdk = {}, set()
    for name, (target, corpora) in native_smoke_specs(host).items():
        try:
            path = sibling(directory, name)
            raw = path.read_bytes()
            report = strict_json(raw)
            if (report["status"] != "PASS" or report["analysisTarget"] != target
                    or report["archiveSHA256"] != archive_sha or set(report["cells"]) != set(corpora)):
                raise ValueError("the report does not cover the expected archive, target, and corpora")
            for corpus in corpora:
                sdk.add(verify_smoke_cell(report["cells"][corpus], corpus, target, manifest, fixtures[corpus],
                                          catalogs[corpus], queries))
            records[name] = hashlib.sha256(raw).hexdigest()
        except (OSError, KeyError, TypeError, ValueError, IndexError, AttributeError) as error:
            raise ValueError(f"Invalid native smoke evidence {name}: {error}") from error
    if len(sdk) != 1:
        raise ValueError("Native smoke evidence uses different SDK executables on one host")
    return records, sdk.pop()


def record_evidence(args):
    archive = Path(args.archive)
    manifest = verify_archive(archive, args.sha256)
    if manifest.get("dirty") is not False or not reproduced_binaries(manifest):
        raise ValueError("Release evidence requires a clean source and independently reproduced binaries")
    target = manifest["goos"] + "/" + manifest["goarch"]
    report = {
        "format": 1, "phase": "qualification" if args.soak else "smoke", "revision": manifest["revision"],
        "version": manifest["version"], "target": target,
        "archive": archive.name, "sha256": args.sha256, "manifestSHA256": hashlib.sha256(encoded(manifest)).hexdigest(),
        "tests": test_evidence(args.tests, target=target, require_soak=bool(args.soak)),
        "testLogs": {Path(path).name: digest(path) for path in args.tests},
        "backend": manifest["backend"], "goVersion": manifest["goVersion"], "cleanup": True,
    }
    macos_path = getattr(args, "macos_evidence", None)
    windows_path = getattr(args, "windows_evidence", None)
    signing = manifest["signing"]["status"]
    if signing == "developer-id":
        if windows_path or not macos_path or Path(macos_path).resolve().parent != archive.resolve().parent:
            raise ValueError("Signed macOS archive requires sibling native authentication evidence")
        verify_macos_evidence(archive.parent, manifest, archive.name, args.sha256, read_json(macos_path))
        report["macosAuthentication"] = {"file": Path(macos_path).name, "sha256": digest(macos_path)}
    elif signing == "authenticode":
        if macos_path or not windows_path or Path(windows_path).resolve().parent != archive.resolve().parent:
            raise ValueError("Signed Windows archive requires sibling native authentication evidence")
        verify_windows_evidence(archive.parent, manifest, archive.name, args.sha256, read_json(windows_path),
                                getattr(args, "windows_publisher_subject", None))
        report["windowsAuthentication"] = {"file": Path(windows_path).name, "sha256": digest(windows_path)}
    elif macos_path or windows_path:
        raise ValueError("An unsigned archive cannot carry native authentication evidence")
    previous_path = getattr(args, "previous_release", None)
    if not previous_path or Path(previous_path).resolve().parent != archive.resolve().parent:
        raise ValueError("Native evidence requires the sibling previous-release verdict")
    # previous_release imports this module, so it is loaded only here.
    import previous_release
    pinned = previous_release.verdict(previous_release.load(), report["target"].replace("/", "-"))
    report["previousRelease"] = previous_release_evidence(previous_path, report["target"], test_outcomes(args.tests)[0], pinned)
    if args.soak:
        soak = validate_soak(read_json(args.soak))
        if soak.get("platform") != manifest["goos"] + "/" + manifest["goarch"]:
            raise ValueError("Soak platform differs from packaged target")
        if soak.get("backendVersion") != manifest["backend"]["variant"]:
            raise ValueError("Soak backend differs from packaged backend")
        report["soak"] = {"file": Path(args.soak).name, "sha256": digest(args.soak), "durationSeconds": soak["durationSeconds"], "seed": soak["seed"]}
        report["semanticSmoke"], _ = native_smoke_evidence(archive.parent, manifest, args.sha256)
    Path(args.output).write_bytes(encoded(report))
    print(args.output)


def standalone_name(version, target):
    return f"goplsd-engine_{version}_{target.replace('/', '_')}.zip"


def unsigned_broker(directory, manifest, *, engine=False):
    if manifest["signing"] != UNSIGNED_SIGNING:
        original = manifest["signing"]["unsigned"]
        manifest = verify_archive(sibling(directory, original["archive"]), original["sha256"], engine=engine)
    return manifest["files"]["bin/goplsd"]


def standalone_evidence(directory, native, previous, supporting):
    """Match both products before signing and check the final ZIP used on the fresh runner."""
    target = native["goos"] + "/" + native["goarch"]
    slug = target.replace("/", "-")
    path = sibling(directory, f"engine-lifecycle-{slug}.json")
    data = path.read_bytes()
    result = strict_json(data.decode("utf-8"))
    name = standalone_name(native["version"], target)
    checksum = result["archiveSHA256"]
    manifest = verify_archive(sibling(directory, name), checksum, engine=True)
    if (any(native[key] != manifest[key] for key in ("goos", "goarch", "version", "revision", "goVersion", "sourceDate"))
            or manifest["dirty"] is not False):
        raise ValueError("Standalone archive differs from the native candidate")
    expected = {"target": slug, "version": manifest["version"], "revision": manifest["revision"],
                "brokerSHA256": manifest["files"]["bin/goplsd"]["sha256"], "archiveSHA256": checksum,
                "cli": "pass", "install": "pass", "upgradeAndRollback": previous}
    if native["goos"] == "darwin":
        auth_path = sibling(directory, f"engine-auth-{slug}.json")
        auth_bytes = auth_path.read_bytes()
        auth = verify_macos_evidence(directory, manifest, name, checksum,
                                     strict_json(auth_bytes.decode("utf-8")), engine=True)
        log = auth["notarization"]
        original = manifest["signing"]["unsigned"]
        if original["archive"] != "unsigned-" + name or log["log"] != f"notary-log-engine-{slug}.json":
            raise ValueError("Unexpected standalone signing input or Apple log name")
        auth_sha = hashlib.sha256(auth_bytes).hexdigest()
        expected["macosAuthentication"] = {"file": auth_path.name, "sha256": auth_sha}
        extra = {auth_path.name: auth_sha, original["archive"]: original["sha256"], log["log"]: log["logSHA256"]}
        if extra.keys() & supporting.keys():
            raise ValueError("Standalone evidence collides with native release inputs")
        supporting.update(extra)
    if previous["verdict"] == "blocked" or result != expected:
        raise ValueError("Standalone CLI, installation, upgrade or rollback differs from the qualified input")
    if unsigned_broker(directory, native) != unsigned_broker(directory, manifest, engine=True):
        raise ValueError("The standalone broker differs from the broker in the native qualification")
    record = {"archive": name, "brokerSHA256": result["brokerSHA256"], "lifecycleSHA256": hashlib.sha256(data).hexdigest(),
              "cli": result["cli"], "install": result["install"], "upgradeAndRollback": previous["test"],
              "signing": "developer-id-notarized" if native["goos"] == "darwin" else "unsigned"}
    return record, checksum, manifest["engine"]


def read_campaign(path):
    data = Path(path).read_bytes()
    summary = strict_json(data.decode("utf-8"))
    if not isinstance(summary, dict):
        raise ValueError("Expected a semantic campaign report")
    return summary, {"file": Path(path).name, "sha256": hashlib.sha256(data).hexdigest()}


def collect_evidence(directory, jobs, expected_revision, require_macos_signing=False, windows_publisher_subject=None,
                     campaign=None, *, include_standalone=False, engine_campaign=None):
    if include_standalone and not require_macos_signing:
        raise ValueError("Standalone distribution requires authenticated macOS packages")
    if engine_campaign is not None and not include_standalone:
        raise ValueError("A standalone semantic campaign requires standalone distribution")
    native_packages = {}
    standalone = {}
    engine_archives = {}
    engine_identity = None
    if not isinstance(jobs, dict) or set(jobs) != {"native", "quality"} or any(value.get("result") != "success" for value in jobs.values()):
        raise ValueError("Every mandatory workflow job must succeed")
    reports = [read_json(path) for path in sorted(Path(directory).glob("qualification-*.json"))]
    if {report.get("target") for report in reports} != TARGETS or len(reports) != len(TARGETS):
        raise ValueError("Missing or duplicate supported native target evidence")
    identities = set()
    signing = {}
    supporting = {}
    semantic_smoke = {}
    upgrades = {}
    pinned = pinned_previous_releases(expected_revision)
    for report in reports:
        if report.get("format") != 1 or report.get("phase") != "qualification" or report.get("revision") != expected_revision or not report.get("cleanup"):
            raise ValueError("Mismatched source revision, incomplete qualification, or missing cleanup")
        archive_name = str(portable_name(report["archive"]))
        if "/" in archive_name:
            raise ValueError("Evidence must reference a sibling archive")
        manifest = verify_archive(Path(directory) / archive_name, report["sha256"])
        if report["manifestSHA256"] != hashlib.sha256(encoded(manifest)).hexdigest() or manifest["revision"] != expected_revision or manifest["dirty"]:
            raise ValueError("Artifact manifest does not match candidate evidence")
        if not reproduced_binaries(manifest):
            raise ValueError("Candidate binaries were not reproduced")
        if manifest["goos"] + "/" + manifest["goarch"] != report["target"] or manifest["backend"] != report["backend"] or manifest["goVersion"] != report["goVersion"] or manifest["version"] != report["version"]:
            raise ValueError("Candidate target/backend/compiler differs from evidence")
        status = manifest["signing"]["status"]
        signing[report["target"]] = status
        if status != "unsigned":
            field = "macosAuthentication" if status == "developer-id" else "windowsAuthentication"
            if ({"macosAuthentication", "windowsAuthentication"} & set(report)) != {field}:
                raise ValueError("Signed platform must include exactly its native authentication evidence")
            reference = report[field]
            evidence_path = sibling(directory, reference.get("file", ""))
            if digest(evidence_path) != reference.get("sha256"):
                raise ValueError("Native authentication evidence digest mismatch")
            evidence = read_json(evidence_path)
            if status == "developer-id":
                verify_macos_evidence(directory, manifest, archive_name, report["sha256"], evidence)
                supporting[evidence["notarization"]["log"]] = evidence["notarization"]["logSHA256"]
                signing[report["target"]] = "developer-id-notarized"
            else:
                verify_windows_evidence(directory, manifest, archive_name, report["sha256"], evidence, windows_publisher_subject)
            unsigned = manifest["signing"]["unsigned"]
            supporting.update({unsigned["archive"]: unsigned["sha256"], evidence_path.name: reference["sha256"]})
        elif "macosAuthentication" in report or "windowsAuthentication" in report:
            raise ValueError("Unsigned evidence falsely claims native authentication")
        elif require_macos_signing and manifest["goos"] == "darwin":
            raise ValueError("Publication requires Developer ID signatures and notarization for both macOS targets")
        elif windows_publisher_subject and manifest["goos"] == "windows":
            raise ValueError("Publication requires Authenticode signatures for both Windows executables")
        logs = []
        for name, checksum in report.get("testLogs", {}).items():
            if "/" in str(portable_name(name)) or digest(Path(directory) / name) != checksum:
                raise ValueError("Native test log digest mismatch")
            logs.append(Path(directory) / name)
        if report.get("tests") != test_evidence(logs, target=report["target"], require_soak=True):
            raise ValueError("Recorded mandatory tests do not match the native test logs")
        upgrade = report.get("previousRelease")
        if not isinstance(upgrade, dict):
            raise ValueError("Native evidence lacks the previous-release upgrade verdict")
        verdict_path = sibling(directory, upgrade.get("file", ""))
        # The pin is checked again here: coherent job evidence must not turn
        # a target pinned ready into a blocked one with a skipped test.
        if digest(verdict_path) != upgrade.get("sha256") or previous_release_evidence(verdict_path, report["target"], test_outcomes(logs)[0], pinned[report["target"].replace("/", "-")]) != upgrade:
            raise ValueError("Previous-release verdict differs from its upgrade test evidence")
        upgrades[report["target"]] = {key: upgrade[key] for key in ("version", "verdict", "reason")}
        if include_standalone and report["target"] in STANDALONE_TARGETS:
            record, checksum, identity = standalone_evidence(directory, manifest, upgrade, supporting)
            if engine_identity is not None and engine_identity != identity:
                raise ValueError("Standalone targets embed different engines")
            engine_identity = identity
            standalone[report["target"]] = record
            engine_archives[record["archive"]] = checksum
        soak_ref = report.get("soak", {})
        soak_name = str(portable_name(soak_ref.get("file", "")))
        if "/" in soak_name or digest(Path(directory) / soak_name) != soak_ref.get("sha256"):
            raise ValueError("Soak report digest mismatch")
        soak = validate_soak(read_json(Path(directory) / soak_name))
        if soak.get("platform") != manifest["goos"] + "/" + manifest["goarch"]:
            raise ValueError("Soak platform differs from packaged target")
        if soak.get("backendVersion") != manifest["backend"]["variant"] or soak["durationSeconds"] != soak_ref.get("durationSeconds") or soak["seed"] != soak_ref.get("seed"):
            raise ValueError("Soak workload/backend evidence differs from candidate")
        observed_smoke, sdk = native_smoke_evidence(directory, manifest, report["sha256"])
        if report["target"] in standalone:
            native_packages[report["target"]] = {
                "archiveSHA256": report["sha256"], "sdkSHA256": sdk,
                "candidateSHA256": manifest["files"]["bin/goplsd"]["sha256"],
                "backendSHA256": manifest["files"]["bin/gopls"]["sha256"],
            }
        if report.get("semanticSmoke") != observed_smoke:
            raise ValueError("Native smoke evidence digest mismatch")
        semantic_smoke[report["target"]] = observed_smoke
        identities.add((manifest["version"], manifest["revision"], manifest["goVersion"], manifest["backend"]["variant"], manifest["backend"]["patchSHA256"]))
    if len(identities) != 1:
        raise ValueError("Platform evidence describes different release candidates")
    accepted = {"format": 1, "qualified": True, "revision": expected_revision, "version": reports[0]["version"],
                "targets": sorted(TARGETS), "artifacts": {report["archive"]: report["sha256"] for report in reports},
                "signing": signing, "supportingArtifacts": supporting, "previousRelease": upgrades,
                "semanticSmoke": semantic_smoke, "publication": "not-performed"}
    if include_standalone:
        if standalone.keys() != STANDALONE_TARGETS or engine_archives.keys() & accepted["artifacts"].keys():
            raise ValueError("Expected distinct standalone archives for every Linux and macOS target")
        accepted["standalone"] = {"engine": engine_identity, "targets": standalone}
        accepted["artifacts"].update(engine_archives)
        if campaign is None or engine_campaign is None or Path(campaign).name == Path(engine_campaign).name:
            raise ValueError("Standalone distribution requires both semantic campaign reports")
    if campaign is not None:
        summary, accepted["semanticCampaign"] = read_campaign(campaign)
        hosts = {"linux/amd64", "darwin/arm64"}
        observed = summary.get("hosts", {})
        archives = {report["target"]: report["sha256"] for report in reports}
        if (summary.get("scope") != "native host semantic matrix" or summary.get("status") != "PASS"
                or summary.get("matrixJobResult") != "success" or summary.get("candidateRevision") != expected_revision or not isinstance(observed, dict) or observed.keys() != hosts
                or any(not isinstance(row, dict) or row.get("status") != "PASS"
                       or row.get("archiveSHA256") != archives[host] or not row.get("cells")
                       for host, row in observed.items())):
            raise ValueError("Semantic campaign evidence differs from the qualified release archives")
        if include_standalone:
            import acceptance_release

            engine, accepted["standalone"]["semanticCampaign"] = read_campaign(engine_campaign)
            acceptance_release.verify_pair(summary, engine, expected_revision, native_packages, standalone, engine_archives)
    return accepted


def changelog_section(text, version):
    # A release section starts at "## <version>" and ends at the next heading
    # of the same level. Other versions' notes are never published by mistake.
    lines = text.splitlines()
    start = [index for index, line in enumerate(lines) if re.fullmatch(rf"## {re.escape(version)}(?: - \d{{4}}-\d{{2}}-\d{{2}})?", line)]
    if len(start) != 1:
        raise ValueError(f"CHANGELOG must contain exactly one '## {version}' section")
    body = []
    for line in lines[start[0] + 1:]:
        if line.startswith("## "):
            break
        body.append(line)
    notes = "\n".join(body).strip()
    if not notes:
        raise ValueError(f"CHANGELOG section for {version} is empty")
    return notes + "\n"


def release_checksums(accepted):
    checksums = {**accepted["artifacts"], **accepted["supportingArtifacts"]}
    return "".join(f"{checksum}  {name}\n" for name, checksum in sorted(checksums.items())).encode()


def stage_release(directory, acceptance_path, version, revision, changelog, output, require_macos_signing=False,
                  windows_publisher_subject=None, *, include_standalone=False):
    """Verify a qualified candidate again and copy its public files.

    The staged directory is the complete asset list of one release. Nothing is
    rebuilt: the archives are the bytes that passed native qualification.
    """
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?", version) or not re.fullmatch(r"[0-9a-f]{40}", revision):
        raise ValueError("Release staging requires a version and a complete source revision")
    directory = Path(directory)
    accepted = read_json(acceptance_path)
    # Recompute the inventory from the retained evidence instead of trusting
    # the stored summary: logs, soak reports and archives are checked again.
    if include_standalone != ("standalone" in accepted):
        raise ValueError("Stored acceptance inventory differs from the requested distribution")
    campaign = sibling(directory, accepted["semanticCampaign"]["file"]) if "semanticCampaign" in accepted else None
    engine = accepted.get("standalone", {}).get("semanticCampaign")
    engine_campaign = sibling(directory, engine["file"]) if engine is not None else None
    recomputed = collect_evidence(directory, {"native": {"result": "success"}, "quality": {"result": "success"}},
                                  revision, require_macos_signing, windows_publisher_subject, campaign,
                                  include_standalone=include_standalone, engine_campaign=engine_campaign)
    if accepted != recomputed:
        raise ValueError("Stored acceptance inventory differs from the retained qualification evidence")
    if accepted["version"] != version:
        raise ValueError(f"Qualified candidate is {accepted['version']}, not {version}")
    notes = changelog_section(Path(changelog).read_text(encoding="utf-8"), version)
    archives = {}
    sidecars = {}
    targets = set()
    engines = {standalone_name(version, target) for target in STANDALONE_TARGETS} if include_standalone else set()
    for name, checksum in sorted(accepted["artifacts"].items()):
        archive = directory / str(portable_name(name))
        manifest = verify_archive(archive, checksum, engine=name in engines)
        target = (manifest["goos"], manifest["goarch"])
        package = "goplsd-engine" if name in engines else "goplsd"
        if name != f"{package}_{version}_{target[0]}_{target[1]}.zip":
            raise ValueError(f"Archive name does not identify its version and target: {name}")
        if name not in engines:
            targets.add("/".join(target))
        sidecar = archive.with_suffix(".manifest.json")
        if sidecar.read_bytes() != encoded(manifest):
            raise ValueError(f"Sibling manifest differs from the archived manifest: {sidecar.name}")
        # A checksum file written on Windows ends its line with CRLF, which
        # `sha256sum --check` reads as part of the file name. Compare the text
        # and publish one canonical LF form for every target.
        expected_line = f"{checksum}  {name}\n"
        if archive.with_suffix(".sha256").read_text(encoding="utf-8") != expected_line:
            raise ValueError(f"Sibling checksum differs from the qualified digest: {name}")
        # Keep the content that was compared. A sidecar replaced after this
        # point cannot reach the release; the archive copy is hashed below.
        archives[name] = archive
        sidecars[sidecar.name] = encoded(manifest)
        sidecars[archive.with_suffix(".sha256").name] = expected_line.encode()
    if targets != TARGETS:
        raise ValueError("Qualified candidate does not cover every supported target")
    output = Path(output).absolute()
    if output.exists() or output.is_symlink():
        raise ValueError("Staging destination already exists; select a new directory")
    assets = output / "assets"
    assets.mkdir(parents=True)
    for name, path in archives.items():
        shutil.copyfile(path, assets / name)
    for name, data in sidecars.items():
        (assets / name).write_bytes(data)
    for name, checksum in accepted["supportingArtifacts"].items():
        if name in archives or name in sidecars or name in {"SHA256SUMS", "acceptance.json"}:
            raise ValueError("Supporting evidence collides with a release asset")
        shutil.copyfile(sibling(directory, name), assets / name)
        if digest(assets / name) != checksum:
            raise ValueError("Supporting evidence changed during staging")
    (assets / "SHA256SUMS").write_bytes(release_checksums(accepted))
    (assets / "acceptance.json").write_bytes(encoded(accepted))
    # The copy is verified once more so a concurrent change of the evidence
    # directory cannot publish bytes that differ from the qualified digests.
    for name, checksum in accepted["artifacts"].items():
        verify_archive(assets / name, checksum, engine=name in engines)
    rows = "".join(f"| `{name}` | `{checksum}` |\n" for name, checksum in sorted(accepted["artifacts"].items()))
    windows = ("Both Windows executables carry Authenticode signatures.\n" if windows_publisher_subject
               else "Windows executables are unsigned.\n")
    (output / "notes.md").write_bytes((
        notes + f"\n## Archives\n\nSource revision `{revision}`. Publisher status is recorded per target in\n"
        "`acceptance.json`. macOS release executables require Developer ID signing and notarization;\n"
        "Linux executables are unsigned. " + windows + "Verify archive provenance with\n"
        "`qualification.intoto.jsonl`. The `unsigned-` archives retain the reproducible signing inputs. See the\n"
        f"[release policy](https://github.com/go-extras/goplsd/blob/{revision}/docs/releases.md).\n\n"
        "| Archive | SHA-256 |\n| --- | --- |\n" + rows
    ).encode())
    return {"version": version, "revision": revision, "prerelease": "-" in version, "notes": str(output / "notes.md"), "assets": sorted(str(path) for path in assets.iterdir())}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    build = commands.add_parser("build")
    build.add_argument("--version", required=True)
    selected = build.add_mutually_exclusive_group(required=True)
    selected.add_argument("--backend")
    selected.add_argument("--engine", action="store_true", help="build an unsigned standalone engine candidate")
    build.add_argument("--backend-rebuild")
    build.add_argument("--output", default="dist")
    build.add_argument("--allow-dirty", action="store_true")
    for name in ("verify", "extract", "record"):
        command = commands.add_parser(name)
        command.add_argument("--archive", required=True)
        command.add_argument("--sha256", required=True)
        if name != "record":
            command.add_argument("--engine", action="store_true", help="expect a standalone engine candidate")
        if name == "extract":
            command.add_argument("--destination", required=True)
        if name == "record":
            command.add_argument("--tests", action="append", required=True)
            command.add_argument("--previous-release", required=True, help="the target's verdict from previous_release.py prepare")
            command.add_argument("--soak")
            command.add_argument("--macos-evidence")
            command.add_argument("--windows-evidence")
            command.add_argument("--windows-publisher-subject")
            command.add_argument("--output", required=True)
    collect = commands.add_parser("collect")
    collect.add_argument("--directory", required=True)
    collect.add_argument("--jobs-json", required=True)
    collect.add_argument("--revision", required=True)
    collect.add_argument("--output", required=True)
    collect.add_argument("--require-macos-signing", action="store_true")
    collect.add_argument("--include-standalone", action="store_true")
    collect.add_argument("--windows-publisher-subject")
    collect.add_argument("--campaign")
    collect.add_argument("--engine-campaign", help="standalone semantic matrix from the same qualification run")
    stage = commands.add_parser("stage")
    stage.add_argument("--directory", required=True)
    stage.add_argument("--acceptance", required=True)
    stage.add_argument("--version", required=True)
    stage.add_argument("--revision", required=True)
    stage.add_argument("--changelog", default=str(ROOT / "CHANGELOG.md"))
    stage.add_argument("--output", required=True)
    stage.add_argument("--require-macos-signing", action="store_true")
    stage.add_argument("--include-standalone", action="store_true")
    stage.add_argument("--windows-publisher-subject")
    args = parser.parse_args()
    if args.command == "build":
        build_bundle(args)
    elif args.command == "verify":
        print(json.dumps(verify_archive(args.archive, args.sha256, engine=args.engine)))
    elif args.command == "extract":
        extract_archive(args.archive, args.sha256, args.destination, engine=args.engine)
        print(args.destination)
    elif args.command == "record":
        record_evidence(args)
    elif args.command == "stage":
        print(json.dumps(stage_release(args.directory, args.acceptance, args.version, args.revision, args.changelog, args.output,
                                       args.require_macos_signing, args.windows_publisher_subject, include_standalone=args.include_standalone)))
    else:
        result = collect_evidence(args.directory, json.loads(args.jobs_json), args.revision,
                                  args.require_macos_signing, args.windows_publisher_subject, args.campaign,
                                  include_standalone=args.include_standalone, engine_campaign=args.engine_campaign)
        Path(args.output).write_bytes(encoded(result))
        print(json.dumps(result))


if __name__ == "__main__":
    # Windows pipes can inherit a legacy code page even when filesystem paths
    # contain Unicode. The release CLI emits UTF-8 independently of that locale.
    sys.stdout.reconfigure(encoding="utf-8")
    sys.stderr.reconfigure(encoding="utf-8", errors="backslashreplace")
    try:
        main()
    except (ValueError, OSError, KeyError, zipfile.BadZipFile, subprocess.SubprocessError) as error:
        print(f"release: {error}", file=sys.stderr)
        raise SystemExit(1)

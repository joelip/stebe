#!/usr/bin/env bash
# Builds the headless Mac Catalyst host for a SwiftUI application. `internal/hostpool` runs it.
#   1. Resolves `.xcodeproj` or `<appDir>/stebe_target.json` via `resolve_xcode_target.py`.
#   2. Runs `SwiftSyntaxAnalyzer --instrument-src` on a staged copy of SwiftUI modules and host sources
#      (leaving the application's source tree untouched on disk).
#   3. Compiles the app against the active iPhoneOS SDK, links the prebuilt StebeKit, retags the Mach-O
#      platform 2 -> 6 (Mac Catalyst, zero Simulator), and symlinks read-only bundle resources.
#   4. Writes `<outDir>/host.json` describing how to launch the result.

set -euo pipefail

if [[ $# -lt 2 ]]; then
    echo "Usage: $0 <appDirOrXcodeproj> <outDir>" >&2
    exit 2
fi

INPUT_TARGET="$1"
OUT_DIR="$2"
mkdir -p "$OUT_DIR/renders"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
ANALYZER_SCRIPT="$REPO_ROOT/swift/SwiftSyntaxAnalyzer/run_analyzer.sh"
RESOLVER_SCRIPT="$SCRIPT_DIR/resolve_xcode_target.py"
KIT_DIR="$("$SCRIPT_DIR/build_kit.sh")"

CACHE_ROOT="${TMPDIR:-/tmp}/stebe-exporter-cache-v5"
mkdir -p "$CACHE_ROOT/modules" "$CACHE_ROOT/git-extracts"

SDK_PATH="$(xcrun --sdk iphoneos --show-sdk-path)"
IOS_SDK_VERSION="${STEBE_IOS_SDK_VERSION:-$(xcrun --sdk iphoneos --show-sdk-version)}"
TARGET_TRIPLE="arm64-apple-ios${IOS_SDK_VERSION}"

PLAN_JSON="$CACHE_ROOT/plan-$$.json"
trap 'python3 -c "import pathlib,sys; pathlib.Path(sys.argv[1]).unlink(missing_ok=True)" "$PLAN_JSON"' EXIT

AST_PATH="${STEBE_AST_REPORT_PATH:-$OUT_DIR/ast_analysis.json}"

python3 - "$RESOLVER_SCRIPT" "$KIT_DIR" "$SCRIPT_DIR" "$REPO_ROOT/swift/SwiftSyntaxAnalyzer/main.swift" "$INPUT_TARGET" "$AST_PATH" "$CACHE_ROOT" "$PLAN_JSON" <<'PY'
import hashlib, importlib.util, json, os, pathlib, re, subprocess, sys

resolver_path = pathlib.Path(sys.argv[1])
kit_dir = pathlib.Path(sys.argv[2])
exp_dir = pathlib.Path(sys.argv[3])
analyzer_main = pathlib.Path(sys.argv[4])
input_target = sys.argv[5]
ast_path = pathlib.Path(sys.argv[6])
cache_root = pathlib.Path(sys.argv[7])
plan_out = pathlib.Path(sys.argv[8])

spec = importlib.util.spec_from_file_location("resolve_xcode_target", str(resolver_path))
mod_resolver = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod_resolver)
target_cfg = mod_resolver.resolve_target(input_target)

app_dir = pathlib.Path(target_cfg["appDirectory"])
base_dir = target_cfg["baseSourceDirectory"]
excludes = list(target_cfg.get("excludeSubstrings", []))
host_swift_version = str(target_cfg.get("hostSwiftVersion", "6"))
host_package_name = target_cfg.get("hostPackageName", "")
host_swift_flags = list(target_cfg.get("hostSwiftFlags", []))

def should_exclude(path_str: str, extra_excludes=None) -> bool:
    if "/.build/" in path_str or "/.stebe" in path_str or "/SelfTest/" in path_str or "/Tests/" in path_str:
        return True
    for ex in excludes + (extra_excludes or []):
        if ex and ex in path_str:
            return True
    return False

def collect_swift_files(dirs, extra_excludes=None):
    files = []
    for d in dirs:
        dp = pathlib.Path(os.path.expanduser(d))
        if dp.is_file() and dp.suffix == ".swift":
            if not should_exclude(str(dp), extra_excludes):
                files.append(str(dp))
        elif dp.is_dir():
            for p in sorted(dp.rglob("*.swift")):
                if not should_exclude(str(p), extra_excludes):
                    files.append(str(p))
    return sorted(set(files))

def hash_files(tag: str, paths):
    h = hashlib.sha256()
    h.update(tag.encode())
    for p_str in paths:
        p = pathlib.Path(p_str)
        if not p.is_file():
            continue
        h.update(p_str.encode())
        h.update(b"\0")
        h.update(p.read_bytes())
        h.update(b"\0")
    return h.hexdigest()[:20]

analyzer_sig = hash_files("analyzer:", [str(analyzer_main)])

def prune_nested_directories(dirs):
    resolved = []
    for d in dirs:
        p = pathlib.Path(d).resolve()
        if p.exists() and p not in resolved:
            resolved.append(p)
    pruned = []
    for p in resolved:
        if any(other != p and other in p.parents for other in resolved):
            continue
        pruned.append(str(p))
    return pruned

explicit_host_dirs = prune_nested_directories(target_cfg.get("hostSourceDirectories", []))
if explicit_host_dirs:
    host_source_dirs = explicit_host_dirs
    extra_root_swift_files = sorted(
        str(p.resolve())
        for p in app_dir.glob("*.swift")
        if p.is_file() and not should_exclude(str(p.resolve()))
    )
else:
    host_source_dirs = [str(app_dir.resolve())]
    extra_root_swift_files = []

# Discover optional StebeApplicationScenarios conformer in host sources or top-level app_dir
pat = re.compile(r'\b(?:struct|class|enum)\s+([A-Za-z_][A-Za-z0-9_]*)\s*:\s*[^{]*\bStebeApplicationScenarios\b')
app_type = ""
for p_str in collect_swift_files(host_source_dirs) + extra_root_swift_files:
    txt = pathlib.Path(p_str).read_text(encoding="utf-8", errors="ignore")
    m = pat.search(txt)
    if m:
        app_type = m.group(1)
        break

locked_scheme = ""
if ast_path.is_file():
    try:
        ast_data = json.loads(ast_path.read_text(encoding="utf-8"))
        locked_scheme = ast_data.get("lockedColorScheme", "") or ""
    except Exception:
        pass

modules_plan = []
running_dep_hashes = {}

for mod in target_cfg.get("modules", []):
    name = mod["name"]
    pkg_name = mod.get("packageName", "")
    swift_ver = str(mod.get("swiftVersion", "6"))
    deps = mod.get("dependencies", [])
    mod_excludes = mod.get("excludeSubstrings", [])
    instrument = bool(mod.get("instrument", False))

    src_dirs = list(mod.get("sourceDirectories", []))
    git_arch = mod.get("gitArchive")
    if git_arch:
        repo_path = os.path.expanduser(git_arch["repoPath"])
        ref = git_arch["ref"]
        subpath = git_arch["subpath"]
        arch_key = hashlib.sha256(f"{repo_path}|{ref}|{subpath}".encode()).hexdigest()[:16]
        extract_dir = cache_root / "git-extracts" / f"{name}-{arch_key}"
        target_subdir = extract_dir / subpath
        if not target_subdir.exists():
            extract_dir.mkdir(parents=True, exist_ok=True)
            cmd = f'git -C "{repo_path}" archive "{ref}" "{subpath}" | tar -xf - -C "{extract_dir}"'
            subprocess.run(cmd, shell=True, check=True)
        src_dirs.append(str(target_subdir))

    mod_files = collect_swift_files(src_dirs, mod_excludes)
    dep_sig = "|".join(f"{d}:{running_dep_hashes.get(d, '')}" for d in deps)
    mod_hash = hash_files(
        f"mod-v4:{analyzer_sig}:{instrument}:{base_dir}:{name}:{pkg_name}:{swift_ver}:{dep_sig}:",
        mod_files,
    )
    running_dep_hashes[name] = mod_hash
    modules_plan.append({
        "name": name,
        "packageName": pkg_name,
        "swiftVersion": swift_ver,
        "instrument": instrument,
        "sourceDirectories": src_dirs,
        "excludeSubstrings": excludes + mod_excludes,
        "files": mod_files,
        "hash": mod_hash,
    })

raw_app_files = sorted(set(collect_swift_files(host_source_dirs) + extra_root_swift_files))

c_and_plist = [str(exp_dir / "Info.plist"), str(exp_dir / "run_exporter.sh")]
if target_cfg.get("configPath"):
    c_and_plist.append(target_cfg["configPath"])
if target_cfg.get("xcodeProjectFilePath"):
    c_and_plist.append(target_cfg["xcodeProjectFilePath"])

def resource_signature(entry):
    # Files are copied into the host, so an edit needs a new host. Directories are linked.
    path = pathlib.Path(entry["sourcePath"])
    stat = path.stat() if path.is_file() else None
    return f"{entry['bundleRelativePath']}=>{path}" + (f"@{stat.st_mtime_ns}:{stat.st_size}" if stat else "")


res_sig = "|".join(resource_signature(r) for r in target_cfg.get("bundleResources", []))
all_mod_sig = "|".join(f"{m['name']}:{m['hash']}" for m in modules_plan)
host_hash = hash_files(
    f"host-v5:{kit_dir.name}:{analyzer_sig}:{app_type}:{locked_scheme}:{target_cfg['bundleIdentifier']}:{target_cfg['productName']}:{host_swift_version}:{host_package_name}:{' '.join(host_swift_flags)}:{all_mod_sig}:{res_sig}:",
    raw_app_files + c_and_plist,
)

plan_out.write_text(json.dumps({
    "appDirectory": str(app_dir),
    "baseSourceDirectory": base_dir,
    "productName": target_cfg["productName"],
    "bundleIdentifier": target_cfg["bundleIdentifier"],
    "deviceFamilies": target_cfg.get("deviceFamilies", []),
    "appType": app_type,
    "lockedColorScheme": locked_scheme,
    "hostHash": host_hash,
    "hostSwiftVersion": host_swift_version,
    "hostPackageName": host_package_name,
    "hostSwiftFlags": host_swift_flags,
    "excludeSubstrings": excludes,
    "hostSourceDirectories": host_source_dirs,
    "extraRootSwiftFiles": extra_root_swift_files,
    "modules": modules_plan,
    "rawAppFiles": raw_app_files,
    "assetCatalogs": target_cfg.get("assetCatalogs", []),
    "bundleResources": target_cfg.get("bundleResources", []),
}, indent=2))
PY

APP_DIR="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["appDirectory"])' "$PLAN_JSON")"
SOURCE_HASH="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["hostHash"])' "$PLAN_JSON")"
CACHE_DIR="$CACHE_ROOT/hosts/$SOURCE_HASH"
APP_BUNDLE="$CACHE_DIR/StebeAppExportHost.app"
HOST_BIN="$APP_BUNDLE/Contents/MacOS/StebeLayerExporterHost"

if [[ ! -x "$HOST_BIN" ]]; then
    BUILD_TMP="$(mktemp -d "${TMPDIR:-/tmp}/stebe-exporter-build.XXXXXX")"
    trap 'python3 -c "import pathlib,shutil,sys; shutil.rmtree(sys.argv[1], ignore_errors=True); pathlib.Path(sys.argv[2]).unlink(missing_ok=True)" "$BUILD_TMP" "$PLAN_JSON"' EXIT

    # 1. Build & cache external and local package modules (instrumenting SwiftUI UI modules on a staged copy)
    mkdir -p "$BUILD_TMP/mod_inc" "$BUILD_TMP/instrumented"
    python3 - "$PLAN_JSON" "$CACHE_ROOT/modules" "$BUILD_TMP/mod_inc" "$BUILD_TMP/instrumented" "$ANALYZER_SCRIPT" "$SDK_PATH" "$TARGET_TRIPLE" <<'PY'
import json, pathlib, shutil, subprocess, sys

plan = json.loads(pathlib.Path(sys.argv[1]).read_text())
mod_cache_root = pathlib.Path(sys.argv[2])
mod_inc = pathlib.Path(sys.argv[3])
inst_root = pathlib.Path(sys.argv[4])
analyzer_script = sys.argv[5]
sdk_path = sys.argv[6]
target = sys.argv[7]
base_dir = plan["baseSourceDirectory"]

for mod in plan["modules"]:
    name = mod["name"]
    h = mod["hash"]
    cdir = mod_cache_root / f"{name}-{h}"
    obj_file = cdir / f"{name}.o"
    swiftmod = cdir / f"{name}.swiftmodule"

    if not (obj_file.exists() and swiftmod.exists()):
        cdir.mkdir(parents=True, exist_ok=True)
        compile_files = list(mod["files"])

        if mod.get("instrument") and mod.get("sourceDirectories"):
            mod_stage = inst_root / name
            mod_stage.mkdir(parents=True, exist_ok=True)
            for idx, sdir in enumerate(mod["sourceDirectories"]):
                sub_dst = mod_stage / f"src_{idx}"
                inst_cmd = [
                    analyzer_script,
                    "--base", base_dir,
                    "--instrument-src", sdir,
                    "--instrument-dst", str(sub_dst),
                ]
                if idx == 0:
                    inst_cmd.append("--emit-probe-runtime")
                for ex in mod.get("excludeSubstrings", []):
                    if ex:
                        inst_cmd.extend(["--exclude", ex])
                subprocess.run(inst_cmd, check=True)
            compile_files = sorted(str(p) for p in mod_stage.rglob("*.swift"))

        cmd = [
            "xcrun", "--sdk", "iphoneos", "swiftc",
            "-sdk", sdk_path,
            "-target", target,
            "-swift-version", mod["swiftVersion"],
            "-parse-as-library",
            "-whole-module-optimization",
            "-Onone",
            "-I", str(mod_inc),
            "-module-name", name,
            "-emit-module",
            "-emit-module-path", str(swiftmod),
            "-emit-object",
            "-o", str(obj_file),
        ]
        if mod["packageName"]:
            cmd.extend(["-package-name", mod["packageName"]])
        cmd.extend(compile_files)
        subprocess.run(cmd, check=True)

    shutil.copy2(obj_file, mod_inc / f"{name}.o")
    shutil.copy2(swiftmod, mod_inc / f"{name}.swiftmodule")
    swiftdoc = cdir / f"{name}.swiftdoc"
    if swiftdoc.exists():
        shutil.copy2(swiftdoc, mod_inc / f"{name}.swiftdoc")
PY

    # 2. Instrument staged copy of host Swift sources (`--rewrite-app-main` + `--emit-probe-runtime`)
    python3 - "$PLAN_JSON" "$BUILD_TMP/instrumented/host" "$ANALYZER_SCRIPT" <<'PY'
import json, pathlib, shutil, subprocess, sys

plan = json.loads(pathlib.Path(sys.argv[1]).read_text())
host_stage = pathlib.Path(sys.argv[2])
analyzer_script = sys.argv[3]
base_dir = plan["baseSourceDirectory"]

host_stage.mkdir(parents=True, exist_ok=True)
for idx, sdir in enumerate(plan["hostSourceDirectories"]):
    sub_dst = host_stage / f"dir_{idx}"
    cmd = [
        analyzer_script,
        "--base", base_dir,
        "--instrument-src", sdir,
        "--instrument-dst", str(sub_dst),
        "--rewrite-app-main",
    ]
    if idx == 0:
        cmd.append("--emit-probe-runtime")
    for ex in plan.get("excludeSubstrings", []):
        if ex:
            cmd.extend(["--exclude", ex])
    subprocess.run(cmd, check=True)

extra_files = plan.get("extraRootSwiftFiles", [])
if extra_files:
    extra_dst = host_stage / "extra_root"
    extra_dst.mkdir(parents=True, exist_ok=True)
    for fpath in extra_files:
        fp = pathlib.Path(fpath)
        if fp.is_file():
            shutil.copy2(fp, extra_dst / fp.name)
PY

    # 3. Generate StebeAppExportEntrypoint.swift (supporting both StebeApplicationScenarios AND zero-config @main App)
    python3 - "$BUILD_TMP/StebeAppExportEntrypoint.swift" "$PLAN_JSON" "$BUILD_TMP/instrumented/host" <<'PY'
import json, pathlib, sys

out_file = pathlib.Path(sys.argv[1])
plan = json.loads(pathlib.Path(sys.argv[2]).read_text())
host_stage = pathlib.Path(sys.argv[3])

app_type = plan.get("appType", "")
locked_scheme = plan.get("lockedColorScheme", "")
bundle_id = plan.get("bundleIdentifier", "com.stebe.app")
product_name = plan.get("productName", "App")

has_autodiscovered_root = any(
    "_stebeMakeAutodiscoveredAppRootView" in p.read_text(encoding="utf-8", errors="ignore")
    for p in host_stage.rglob("*.swift")
)

if not app_type:
    if not has_autodiscovered_root:
        sys.exit(f"run_exporter.sh: neither StebeApplicationScenarios nor @main App WindowGroup found in {plan['appDirectory']}")
    auto_conformer = f"""
struct _StebeAutodiscoveredAppScenarios: StebeApplicationScenarios {{
    var applicationIdentifier: String {{ {json.dumps(bundle_id)} }}
    var applicationDisplayName: String {{ {json.dumps(product_name)} }}
    var defaultScenarioIdentifier: String {{ "default" }}
    var scenarios: [StebeScenario] {{
        [
            StebeScenario(
                id: "default",
                title: "Default Launch",
                description: "Mounted directly from @main App WindowGroup."
            ) {{
                StebeScenarioSession(rootView: {{ _stebeMakeAutodiscoveredAppRootView() }})
            }}
        ]
    }}
}}
"""
    app_type = "_StebeAutodiscoveredAppScenarios"
else:
    auto_conformer = ""

code = f"""import Foundation
import SwiftUI
import UIKit
{auto_conformer}
@main
struct StebeAppExportEntrypoint {{
    static func main() {{
        StebeExporterLauncher.launchHost(app: {{ {app_type}() }}, lockedAppearance: {json.dumps(locked_scheme)})
    }}
}}
"""
out_file.write_text(code)
PY

    # 4. Build StebeAppExportHost.app, compile Assets.car, codesign, and symlink read-only bundleResources (zero SSD copy)
    mkdir -p "$BUILD_TMP/StebeAppExportHost.app/Contents/MacOS" "$BUILD_TMP/StebeAppExportHost.app/Contents/Resources"
    cp "$SCRIPT_DIR/Info.plist" "$BUILD_TMP/StebeAppExportHost.app/Contents/Info.plist"

    python3 - "$PLAN_JSON" "$BUILD_TMP" "$SDK_PATH" "$TARGET_TRIPLE" "$IOS_SDK_VERSION" "$KIT_DIR" "$SCRIPT_DIR/retag_ios_macho_to_catalyst.sh" <<'PY'
import json, os, pathlib, shutil, subprocess, sys

plan = json.loads(pathlib.Path(sys.argv[1]).read_text())
build_tmp = pathlib.Path(sys.argv[2])
sdk_path = sys.argv[3]
target = sys.argv[4]
ios_sdk_version = sys.argv[5]
kit_dir = pathlib.Path(sys.argv[6])
retag_script = sys.argv[7]

app_bundle = build_tmp / "StebeAppExportHost.app"
resources_dir = app_bundle / "Contents" / "Resources"

if plan["assetCatalogs"]:
    cmd = [
        "xcrun", "actool",
        "--output-format", "human-readable-text",
        "--notices", "--warnings",
        "--platform", "iphoneos",
        "--minimum-deployment-target", ios_sdk_version,
        "--target-device", "iphone",
        "--target-device", "ipad",
        "--compress-pngs",
        "--compile", str(resources_dir),
    ] + plan["assetCatalogs"]
    subprocess.run(cmd, check=True, stdout=subprocess.DEVNULL)

staged_host_files = sorted(
    str(p) for p in (build_tmp / "instrumented" / "host").rglob("*.swift")
    if "/SelfTest/" not in str(p)
)
mod_objs = sorted(str(p) for p in (build_tmp / "mod_inc").glob("*.o"))

swift_cmd = [
    "xcrun", "--sdk", "iphoneos", "swiftc",
    "-sdk", sdk_path,
    "-target", target,
    "-swift-version", plan["hostSwiftVersion"],
    "-parse-as-library",
    "-Onone",
    "-I", str(build_tmp / "mod_inc"),
    "-Xlinker", "-stack_size", "-Xlinker", "0x800000",
    "-I", str(kit_dir),
    # App sources use Stebe types such as `StebeScenario` without importing anything.
    "-Xfrontend", "-import-module", "-Xfrontend", "StebeKit",
    str(kit_dir / "libStebeKit.dylib"),
    "-Xlinker", "-rpath", "-Xlinker", str(kit_dir / "run"),
    "-module-name", "StebeAppExportHost",
]
if plan["hostPackageName"]:
    swift_cmd.extend(["-package-name", plan["hostPackageName"]])
if plan.get("hostSwiftFlags"):
    swift_cmd.extend(plan["hostSwiftFlags"])

# By default swiftc runs one frontend per file, one at a time. A single frontend is fastest for small
# apps because the SDK modules load once. Large apps gain more from type checking in parallel.
swift_cmd.extend(["-whole-module-optimization"] if len(staged_host_files) <= 40 else ["-j", str(os.cpu_count() or 8)])
swift_cmd.extend(staged_host_files)
swift_cmd.append(str(build_tmp / "StebeAppExportEntrypoint.swift"))
swift_cmd.extend(mod_objs)
swift_cmd.extend(["-o", str(build_tmp / "StebeLayerExporterHostRaw")])

subprocess.run(swift_cmd, check=True)
subprocess.run([
    retag_script,
    str(build_tmp / "StebeLayerExporterHostRaw"),
    str(app_bundle / "Contents" / "MacOS" / "StebeLayerExporterHost"),
], check=True)
subprocess.run(["codesign", "-s", "-", "--force", str(app_bundle)], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

# Attach bundleResources AFTER codesign using symlinks for directories (zero gigabyte SSD writes!)
for res in plan["bundleResources"]:
    src = pathlib.Path(res["sourcePath"]).resolve()
    if not src.exists():
        continue
    for base in (resources_dir, app_bundle):
        dst = base / res["bundleRelativePath"]
        dst.parent.mkdir(parents=True, exist_ok=True)
        if dst.is_symlink() or dst.is_file():
            dst.unlink()
        elif dst.is_dir():
            shutil.rmtree(dst)
        if src.is_dir():
            os.symlink(src, dst)
        else:
            shutil.copy2(src, dst)
PY

    mkdir -p "$CACHE_DIR"
    if [[ -d "$APP_BUNDLE" ]]; then
        rm -r "$APP_BUNDLE"
    fi
    mv "$BUILD_TMP/StebeAppExportHost.app" "$APP_BUNDLE"
    if [[ -d "$BUILD_TMP" ]]; then
        rm -r "$BUILD_TMP"
    fi
fi

python3 - "$OUT_DIR/host.json" "$HOST_BIN" "$KIT_DIR/run/Interposer.dylib" "$APP_DIR" "$PLAN_JSON" <<'PY'
import json, pathlib, sys

out, executable, interposer, app_dir, plan = sys.argv[1:]
pathlib.Path(out).write_text(json.dumps({
    "executable": executable,
    "insertLibraries": [interposer],
    "environment": {"STEBE_APP_DIR": app_dir},
    "deviceFamilies": json.loads(pathlib.Path(plan).read_text())["deviceFamilies"],
}))
PY

#!/usr/bin/env bash
# Builds StebeKit (explorer, exporter, host session) and the CoreText interposer once per Stebe version,
# SDK and compiler, so editing an app never recompiles Stebe. Prints the cache directory, which holds:
#   StebeKit.swiftmodule + libStebeKit.dylib   iOS-tagged, for linking an app host against
#   run/libStebeKit.dylib                      Catalyst-tagged, loaded at run time
#   run/Interposer.dylib                       Catalyst-tagged, loaded first at run time

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FRAMEWORK_DIR="$SCRIPT_DIR/../StebeFramework"
CACHE_ROOT="${STEBE_CACHE_DIR:-$HOME/Library/Caches/stebe}/kit"

SDK_PATH="$(xcrun --sdk iphoneos --show-sdk-path)"
IOS_SDK_VERSION="${STEBE_IOS_SDK_VERSION:-$(xcrun --sdk iphoneos --show-sdk-version)}"
# Apps with an older deployment target must still be able to link against the kit.
TARGET_TRIPLE="arm64-apple-ios${IOS_SDK_VERSION}"

SWIFT_FILES=("$FRAMEWORK_DIR"/*.swift "$SCRIPT_DIR"/*.swift)
HASH="$( { cat "${SWIFT_FILES[@]}" "$SCRIPT_DIR"/*.c "$SCRIPT_DIR"/*.m "$SCRIPT_DIR/build_kit.sh"; echo "$SDK_PATH $TARGET_TRIPLE"; xcrun swiftc --version 2>/dev/null; } | shasum -a 256 | cut -c1-16)"
KIT_DIR="$CACHE_ROOT/$HASH"
if [[ -f "$KIT_DIR/run/libStebeKit.dylib" ]]; then
    echo "$KIT_DIR"
    exit 0
fi

mkdir -p "$CACHE_ROOT"
TMP="$(mktemp -d "$CACHE_ROOT/.build.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/obj" "$TMP/out/run"

clang_ios() { xcrun --sdk iphoneos clang -isysroot "$SDK_PATH" -target "$TARGET_TRIPLE" "$@"; }

clang_ios -c "$SCRIPT_DIR/InjectedHostConstructor.c" -o "$TMP/obj/constructor.o" &
clang_ios -fobjc-arc -O2 -c "$SCRIPT_DIR/SimlessTouchInjector.m" -o "$TMP/obj/touch.o" &
clang_ios -fobjc-arc -O2 -c "$SCRIPT_DIR/HeadlessUIKitOverrides.m" -o "$TMP/obj/overrides.o" &
# dyld initialises this library before UIKit, so the sandbox is in place before UIKit reads preferences.
clang_ios -dynamiclib "$SCRIPT_DIR/IosCoreTextDynamicTypeInterposer.c" "$SCRIPT_DIR/HostSandbox.c" \
    -framework CoreText -framework CoreGraphics -framework CoreFoundation -framework Security \
    -Wl,-undefined,dynamic_lookup -Wno-deprecated -install_name @rpath/Interposer.dylib \
    -o "$TMP/obj/Interposer.dylib" 2>/dev/null &
for job in $(jobs -p); do wait "$job"; done

xcrun --sdk iphoneos swiftc \
    -sdk "$SDK_PATH" -target "$TARGET_TRIPLE" -swift-version 6 \
    -parse-as-library -O -whole-module-optimization \
    -module-name StebeKit \
    -emit-module -emit-module-path "$TMP/out/StebeKit.swiftmodule" \
    -emit-library -o "$TMP/out/libStebeKit.dylib" \
    -Xlinker -install_name -Xlinker @rpath/libStebeKit.dylib \
    -framework IOKit -framework Network \
    "${SWIFT_FILES[@]}" "$TMP"/obj/*.o >&2

"$SCRIPT_DIR/retag_ios_macho_to_catalyst.sh" "$TMP/out/libStebeKit.dylib" "$TMP/out/run/libStebeKit.dylib"
"$SCRIPT_DIR/retag_ios_macho_to_catalyst.sh" "$TMP/obj/Interposer.dylib" "$TMP/out/run/Interposer.dylib"

# Publish atomically. Another build may have finished the same kit first.
mv "$TMP/out" "$KIT_DIR" 2>/dev/null || [[ -f "$KIT_DIR/run/libStebeKit.dylib" ]]
echo "$KIT_DIR"

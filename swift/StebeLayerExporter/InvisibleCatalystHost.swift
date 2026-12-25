
import Darwin
import Foundation
import MachO
import ObjectiveC
import os
import UIKit

@_silgen_name("stebe_capture_menus")
private func stebeCaptureMenus()

@_silgen_name("stebe_install_non_animated_transitions")
private func stebeInstallNonAnimatedTransitions()

@_silgen_name("stebe_install_display_link_tracking")
private func stebeInstallDisplayLinkTracking()

@_silgen_name("stebe_install_network_isolation")
private func stebeInstallNetworkIsolation()

@_silgen_name("stebe_isolate_webkit_if_loaded")
private func stebeIsolateWebKitIfLoaded()

@_silgen_name("stebe_install_phone_environment")
private func stebeInstallPhoneEnvironment()

@_silgen_name("stebe_set_phone_bounds")
private func stebeSetPhoneBounds(_ width: Double, _ height: Double)

/// Blocks all outbound HTTP/HTTPS network traffic from the app under export so telemetry, CloudKit,
/// or session recorders (such as analytics or session recorders) never upload test artefacts to real servers.
nonisolated private final class StebeOfflineNetworkGuardProtocol: URLProtocol {
    nonisolated override init(request: URLRequest, cachedResponse: CachedURLResponse?, client: (any URLProtocolClient)?) {
        super.init(request: request, cachedResponse: cachedResponse, client: client)
    }

    nonisolated override class func canInit(with request: URLRequest) -> Bool {
        guard let scheme = request.url?.scheme?.lowercased() else { return false }
        return scheme == "http" || scheme == "https"
    }

    nonisolated override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }

    nonisolated override func startLoading() {
        client?.urlProtocol(self, didFailWithError: URLError(.notConnectedToInternet))
    }

    nonisolated override func stopLoading() {}
}

/// Keeps the Mac Catalyst render host completely invisible with zero Dock icon,
/// zero window focus steal, suppressed AppKit context menus, isolated per-replay disk storage,
/// blocked outbound network requests, and iOS-on-Mac reporting.
public enum InvisibleCatalystHost {
    private nonisolated(unsafe) static var hasSwizzledAppKitWindows = false
    private nonisolated(unsafe) static var hasInstalledSandboxRedirects = false
    private nonisolated(unsafe) static var sandboxSeedFiles: [String: Data] = [:]

    nonisolated public static let isolatedSandboxRootUrl: URL = {
        // The broker gives each host its own TMPDIR and deletes it afterwards, even when the host was killed.
        // `NSTemporaryDirectory()` ignores that variable.
        let parent = ProcessInfo.processInfo.environment["TMPDIR"] ?? NSTemporaryDirectory()
        let dir = URL(fileURLWithPath: parent, isDirectory: true)
            .appendingPathComponent("stebe-host-sandbox-\(getpid())", isDirectory: true)
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        atexit { try? FileManager.default.removeItem(at: InvisibleCatalystHost.isolatedSandboxRootUrl) }
        return dir
    }()

    /// Call before UIApplicationMain to intercept AppKit window ordering, network, sandbox directories, and Reduce Motion + AX.
    public static func configureHeadlessRuntime() {
        installOfflineNetworkAndDirectorySandbox()
        installNonAnimatedTransitions()
        stebeInstallDisplayLinkTracking()
        installWindowHiding()
        enableIosAppOnMacProcessReporting()
    }

    /// Call inside the scene delegate when connecting a scene.
    @MainActor
    public static func configureSceneHeadlessState() {
        hideAllAppKitWindows()
        suppressAppKitMenus()
        stebeCaptureMenus()
        UIView.setAnimationsEnabled(false)
    }

    // Accessibility automation and Reduce Motion are interposed inside this process by
    // `IosCoreTextDynamicTypeInterposer.c`. The `_AXSSet...` functions must not be used here: they change
    // the settings of the whole Mac, and they stay changed after the host exits.

    /// Finishes UIKit transitions synchronously. See `HeadlessUIKitOverrides.m`.
    nonisolated public static func installNonAnimatedTransitions() { stebeInstallNonAnimatedTransitions() }

    /// Reports the simulated phone or iPad through `UIScreen.main.bounds` and `UIDevice.current.userInterfaceIdiom`.
    nonisolated public static func installPhoneEnvironment() { stebeInstallPhoneEnvironment() }

    nonisolated static func setPhoneBounds(width: Double, height: Double) { stebeSetPhoneBounds(width, height) }

    /// Configures optional seed files inside the isolated Application Support directory before each replay
    /// (for example, seeding deterministic local store files without touching `~/Library/Application Support`).
    nonisolated public static func setApplicationSupportSeedFiles(_ files: [String: Data]) {
        sandboxSeedFiles = files
        resetIsolatedAppStorageDefaults()
    }

    /// Synchronises AppKit's process appearance (`NSAppearanceNameAqua` / `NSAppearanceNameDarkAqua`)
    /// so Mac Catalyst semantic `UIColor`s and presented `UIViewController` sheets resolve Dark Mode accurately.
    @MainActor
    public static func applyAppKitAppearance(isDark: Bool) {
        guard let nsAppClass = NSClassFromString("NSApplication") as? NSObject.Type,
              let sharedApp = nsAppClass.value(forKey: "sharedApplication") as? NSObject,
              let nsAppearanceClass = NSClassFromString("NSAppearance") as? NSObject.Type
        else { return }
        let name: NSString = isDark ? "NSAppearanceNameDarkAqua" : "NSAppearanceNameAqua"
        let sel = NSSelectorFromString("appearanceNamed:")
        guard nsAppearanceClass.responds(to: sel),
              let appearance = nsAppearanceClass.perform(sel, with: name)?.takeUnretainedValue()
        else { return }
        sharedApp.setValue(appearance, forKey: "appearance")
    }

    /// The app's home. The broker gives every host its own, so all file APIs already agree on it.
    nonisolated private static let homeUrl: URL = {
        guard let home = ProcessInfo.processInfo.environment["CFFIXED_USER_HOME"] else { return isolatedSandboxRootUrl }
        return URL(fileURLWithPath: home, isDirectory: true)
    }()

    nonisolated private static let documentsUrl = homeUrl.appendingPathComponent("Documents", isDirectory: true)
    nonisolated private static let applicationSupportUrl = homeUrl.appendingPathComponent("Library/Application Support", isDirectory: true)
    nonisolated private static let groupContainersUrl = homeUrl.appendingPathComponent("Library/Group Containers", isDirectory: true)

    /// False while the app holds one of its own files open, typically an SQLite store owned by a singleton.
    /// Deleting such a file breaks the app, and keeping it carries data into the next replay.
    nonisolated public static var canResetStorage: Bool { !holdsAppFilesOpen() }

    nonisolated private static func holdsAppFilesOpen() -> Bool {
        func resolved(_ path: String) -> String { path.withCString { realpath($0, nil) }.map { p in defer { free(p) }; return String(cString: p) } ?? path }
        let temporary = resolved(ProcessInfo.processInfo.environment["TMPDIR"] ?? NSTemporaryDirectory())
        let roots = [documentsUrl, applicationSupportUrl, groupContainersUrl].map { resolved($0.path) + "/" }
        let databaseSuffixes = [".sqlite", ".sqlite3", ".db", ".store", ".realm"]
        var path = [CChar](repeating: 0, count: Int(MAXPATHLEN))
        for descriptor in 5..<Int32(min(getdtablesize(), 1024)) where fcntl(descriptor, F_GETPATH, &path) == 0 {
            let name = String(cString: path)
            if roots.contains(where: name.hasPrefix) { return true }
            if name.hasPrefix(temporary), databaseSuffixes.contains(where: name.hasSuffix) { return true }
        }
        return false
    }

    /// Clears `UserDefaults` and the app's files before each replay, so that every replay starts as a first launch.
    nonisolated public static func resetIsolatedAppStorageDefaults() {
        if let bundleId = Bundle.main.bundleIdentifier,
           bundleId.hasPrefix("local.stebe.") || bundleId == "com.stebe.layerexporter"
        {
            UserDefaults.standard.removePersistentDomain(forName: bundleId)
        }
        // Outside the sandbox these are the user's real preferences. System frameworks open suites too, such as
        // com.apple.Accessibility, and clearing one would erase the user's settings.
        let isConfined = getenv("STEBE_HOST_CONFINED") != nil
        for suite in usedDefaultsSuites.withLock({ $0 }) where isConfined && !suite.hasPrefix("com.apple.") {
            UserDefaults.standard.removePersistentDomain(forName: suite)
        }
        let files = FileManager.default
        if canResetStorage {
            for directory in [documentsUrl, applicationSupportUrl, groupContainersUrl] {
                for item in (try? files.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil)) ?? [] {
                    try? files.removeItem(at: item)
                }
            }
        }
        try? files.createDirectory(at: documentsUrl, withIntermediateDirectories: true)
        try? files.createDirectory(at: applicationSupportUrl, withIntermediateDirectories: true)
        for (relPath, data) in sandboxSeedFiles {
            let dst = applicationSupportUrl.appendingPathComponent(relPath)
            try? files.createDirectory(at: dst.deletingLastPathComponent(), withIntermediateDirectories: true)
            try? data.write(to: dst, options: .atomic)
        }
    }

    nonisolated private static let usedDefaultsSuites = OSAllocatedUnfairLock(initialState: Set<String>())

    /// App groups ignore the redirected home and would reach the user's real containers.
    nonisolated private static func installStorageRedirects() {
        let containerSel = #selector(FileManager.containerURL(forSecurityApplicationGroupIdentifier:))
        if let method = class_getInstanceMethod(FileManager.self, containerSel) {
            let block: @convention(block) (AnyObject, String) -> URL? = { _, group in
                let url = groupContainersUrl.appendingPathComponent(group, isDirectory: true)
                try? FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
                return url
            }
            method_setImplementation(method, imp_implementationWithBlock(block))
        }
        let suiteSel = NSSelectorFromString("initWithSuiteName:")
        if let method = class_getInstanceMethod(UserDefaults.self, suiteSel) {
            typealias Original = @convention(c) (Unmanaged<AnyObject>, Selector, NSString?) -> Unmanaged<AnyObject>?
            let original = unsafeBitCast(method_getImplementation(method), to: Original.self)
            let block: @convention(block) (Unmanaged<AnyObject>, NSString?) -> Unmanaged<AnyObject>? = { receiver, suite in
                if let name = suite as String? { usedDefaultsSuites.withLock { _ = $0.insert(name) } }
                return original(receiver, suiteSel, suite)
            }
            method_setImplementation(method, imp_implementationWithBlock(block))
        }
    }

    nonisolated private static func installOfflineNetworkAndDirectorySandbox() {
        guard !hasInstalledSandboxRedirects else { return }
        hasInstalledSandboxRedirects = true

        URLProtocol.registerClass(StebeOfflineNetworkGuardProtocol.self)
        if let cfgClass = NSClassFromString("__NSCFURLSessionConfiguration") ?? NSClassFromString("NSURLSessionConfiguration"),
           let propMethod = class_getInstanceMethod(cfgClass, NSSelectorFromString("protocolClasses"))
        {
            let origImp = method_getImplementation(propMethod)
            typealias OrigFn = @convention(c) (AnyObject, Selector) -> [AnyClass]?
            let origFn = unsafeBitCast(origImp, to: OrigFn.self)
            let sel = NSSelectorFromString("protocolClasses")
            let block: @convention(block) (AnyObject) -> [AnyClass] = { obj in
                var list = origFn(obj, sel) ?? []
                if !list.contains(where: { $0 === StebeOfflineNetworkGuardProtocol.self }) {
                    list.insert(StebeOfflineNetworkGuardProtocol.self, at: 0)
                }
                return list
            }
            method_setImplementation(propMethod, imp_implementationWithBlock(block))
        }

        // Redirect FileManager `.applicationSupportDirectory` and `.documentDirectory` into `isolatedSandboxRootUrl`
        // so `URL.applicationSupportDirectory` and `FileManager.default.urls(for:in:)` never touch `~/Library`.
        let fmClass: AnyClass = FileManager.self
        let urlsSel = #selector(FileManager.urls(for:in:))
        if let m = class_getInstanceMethod(fmClass, urlsSel) {
            let origImp = method_getImplementation(m)
            typealias OrigUrlsFn = @convention(c) (AnyObject, Selector, FileManager.SearchPathDirectory, FileManager.SearchPathDomainMask) -> [URL]
            let origFn = unsafeBitCast(origImp, to: OrigUrlsFn.self)
            let block: @convention(block) (AnyObject, FileManager.SearchPathDirectory, FileManager.SearchPathDomainMask) -> [URL] = { obj, dir, mask in
                if mask.contains(.userDomainMask) {
                    if dir == .applicationSupportDirectory {
                        let sub = InvisibleCatalystHost.applicationSupportUrl
                        try? FileManager.default.createDirectory(at: sub, withIntermediateDirectories: true)
                        return [sub]
                    } else if dir == .documentDirectory {
                        let sub = InvisibleCatalystHost.documentsUrl
                        try? FileManager.default.createDirectory(at: sub, withIntermediateDirectories: true)
                        return [sub]
                    }
                }
                return origFn(obj, urlsSel, dir, mask)
            }
            method_setImplementation(m, imp_implementationWithBlock(block))
        }

        installStorageRedirects()
        stebeInstallNetworkIsolation()
        resetIsolatedAppStorageDefaults()
    }

    nonisolated public static func installWindowHiding() {
        _dyld_register_func_for_add_image { _, _ in
            InvisibleCatalystHost.swizzleAppKitWindowOrderingIfLoaded()
            InvisibleCatalystHost.swizzleAudioPlaybackSilencingIfLoaded()
            stebeIsolateWebKitIfLoaded()
        }
        swizzleAudioPlaybackSilencingIfLoaded()
        DispatchQueue.main.async {
            swizzleAppKitWindowOrderingIfLoaded()
            swizzleAudioPlaybackSilencingIfLoaded()
            hideAllAppKitWindows()
        }
        NotificationCenter.default.addObserver(
            forName: NSNotification.Name("UIWindowDidBecomeVisibleNotification"),
            object: nil,
            queue: .main
        ) { _ in
            hideAllAppKitWindows()
        }
    }

    nonisolated private static func swizzleAppKitWindowOrderingIfLoaded() {
        guard !hasSwizzledAppKitWindows, NSClassFromString("NSWindow") != nil else {
            return
        }
        hasSwizzledAppKitWindows = true

        let noOpSelf: @convention(block) (AnyObject) -> Void = { _ in }
        let noOpWithSender: @convention(block) (AnyObject, AnyObject?) -> Void = { _, _ in }
        let noOpOrderWindow: @convention(block) (AnyObject, Int, Int) -> Void = { _, _, _ in }

        let windowReplacements: [(String, AnyObject)] = [
            ("orderWindow:relativeTo:", unsafeBitCast(noOpOrderWindow, to: AnyObject.self)),
            ("orderFront:", unsafeBitCast(noOpWithSender, to: AnyObject.self)),
            ("makeKeyAndOrderFront:", unsafeBitCast(noOpWithSender, to: AnyObject.self)),
            ("orderFrontRegardless", unsafeBitCast(noOpSelf, to: AnyObject.self)),
        ]

        for className in ["NSWindow", "UINSWindow"] {
            guard let windowClass = NSClassFromString(className) else { continue }
            for (selectorName, block) in windowReplacements {
                if let method = class_getInstanceMethod(windowClass, NSSelectorFromString(selectorName)) {
                    method_setImplementation(method, imp_implementationWithBlock(block))
                }
            }
        }
    }

    private nonisolated(unsafe) static var hasSwizzledAudioPlayback = false

    /// Silences `AVAudioPlayer` playback in headless exploration and rendering so bundled `.m4a`/`.wav` clips
    /// never play through the host Mac's speakers while `AVAudioFile` waveform extraction runs unimpeded.
    nonisolated private static func swizzleAudioPlaybackSilencingIfLoaded() {
        guard !hasSwizzledAudioPlayback, let playerClass = NSClassFromString("AVAudioPlayer") else {
            return
        }
        hasSwizzledAudioPlayback = true

        let silentPlay: @convention(block) (AnyObject) -> Bool = { _ in false }
        let silentPlayAtTime: @convention(block) (AnyObject, TimeInterval) -> Bool = { _, _ in false }
        let silentPrepare: @convention(block) (AnyObject) -> Bool = { _ in true }

        if let m = class_getInstanceMethod(playerClass, NSSelectorFromString("play")) {
            method_setImplementation(m, imp_implementationWithBlock(silentPlay))
        }
        if let m = class_getInstanceMethod(playerClass, NSSelectorFromString("playAtTime:")) {
            method_setImplementation(m, imp_implementationWithBlock(silentPlayAtTime))
        }
        if let m = class_getInstanceMethod(playerClass, NSSelectorFromString("prepareToPlay")) {
            method_setImplementation(m, imp_implementationWithBlock(silentPrepare))
        }
    }

    /// Suppresses the Dock icon (`activationPolicy = 2`, prohibited), hides NSApplication,
    /// and makes every AppKit backing window transparent and click-through.
    nonisolated public static func hideAllAppKitWindows() {
        guard let applicationClass = NSClassFromString("NSApplication") as? NSObject.Type,
              let sharedApplication = applicationClass.value(forKey: "sharedApplication") as? NSObject
        else {
            return
        }

        let setPolicySelector = NSSelectorFromString("setActivationPolicy:")
        typealias SetPolicyFunction = @convention(c) (AnyObject, Selector, Int) -> Bool
        let setPolicyImpl = sharedApplication.method(for: setPolicySelector)
        _ = unsafeBitCast(setPolicyImpl, to: SetPolicyFunction.self)(sharedApplication, setPolicySelector, 2)

        sharedApplication.perform(NSSelectorFromString("hide:"), with: nil)

        typealias SetAlphaFunction = @convention(c) (AnyObject, Selector, CGFloat) -> Void
        typealias SetIgnoresMouseFunction = @convention(c) (AnyObject, Selector, Bool) -> Void
        let setAlphaSelector = NSSelectorFromString("setAlphaValue:")
        let setIgnoresMouseSelector = NSSelectorFromString("setIgnoresMouseEvents:")

        let windows = (sharedApplication.value(forKey: "windows") as? [NSObject]) ?? []
        for window in windows {
            let alphaImpl = window.method(for: setAlphaSelector)
            unsafeBitCast(alphaImpl, to: SetAlphaFunction.self)(window, setAlphaSelector, 0)

            let mouseImpl = window.method(for: setIgnoresMouseSelector)
            unsafeBitCast(mouseImpl, to: SetIgnoresMouseFunction.self)(window, setIgnoresMouseSelector, true)
        }
    }

    /// Prevents AppKit context/edit menus from entering a modal tracking loop in headless mode.
    public static func suppressAppKitMenus() {
        func replaceMethod(_ targetClass: AnyClass?, selectorName: String, isClassMethod: Bool = false, block: Any) {
            guard let targetClass else { return }
            let selector = NSSelectorFromString(selectorName)
            let method = isClassMethod
                ? class_getClassMethod(targetClass, selector)
                : class_getInstanceMethod(targetClass, selector)
            guard let method else { return }
            method_setImplementation(method, imp_implementationWithBlock(block))
        }

        let uikitContextMenuNoOp: @convention(block) (AnyObject, AnyObject?, AnyObject?, CGPoint, AnyObject?) -> Void = { _, _, _, _, _ in }
        replaceMethod(
            NSClassFromString("UINSMenuController"),
            selectorName: "showContextMenu:inWindow:atLocationInWindow:activityItemsConfiguration:",
            block: uikitContextMenuNoOp
        )

        let positionedMenuNoOp: @convention(block) (AnyObject, AnyObject?, CGPoint, AnyObject?) -> Bool = { _, _, _, _ in false }
        replaceMethod(
            NSClassFromString("NSMenu"),
            selectorName: "popUpMenuPositioningItem:atLocation:inView:",
            block: positionedMenuNoOp
        )

        let contextMenuNoOp: @convention(block) (AnyObject, AnyObject?, AnyObject?, AnyObject?) -> Void = { _, _, _, _ in }
        replaceMethod(
            NSClassFromString("NSMenu"),
            selectorName: "popUpContextMenu:withEvent:forView:",
            isClassMethod: true,
            block: contextMenuNoOp
        )

        let contextMenuWithFontNoOp: @convention(block) (AnyObject, AnyObject?, AnyObject?, AnyObject?, AnyObject?) -> Void = { _, _, _, _, _ in }
        replaceMethod(
            NSClassFromString("NSMenu"),
            selectorName: "popUpContextMenu:withEvent:forView:withFont:",
            isClassMethod: true,
            block: contextMenuWithFontNoOp
        )
    }

    /// Makes `ProcessInfo.processInfo.isiOSAppOnMac` return `true` across its runtime subclass chain.
    nonisolated public static func enableIosAppOnMacProcessReporting() {
        let selector = NSSelectorFromString("isiOSAppOnMac")
        let returnTrueBlock: @convention(block) (AnyObject) -> Bool = { _ in true }
        let replacementImp = imp_implementationWithBlock(returnTrueBlock)

        var currentClass: AnyClass? = object_getClass(ProcessInfo.processInfo)
        while let targetClass = currentClass {
            if let method = class_getInstanceMethod(targetClass, selector),
               class_getMethodImplementation(targetClass, selector) != replacementImp
            {
                if !class_addMethod(targetClass, selector, replacementImp, method_getTypeEncoding(method)) {
                    method_setImplementation(method, replacementImp)
                }
            }
            currentClass = class_getSuperclass(targetClass)
        }
    }
}

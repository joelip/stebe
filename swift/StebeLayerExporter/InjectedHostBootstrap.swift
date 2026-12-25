// Hosts an application that Xcode built, without recompiling it. The app launches with its own delegates, but
// the call that creates its UI is held back until the first replay, when the simulated device is known.
// Later replays in the same process connect a new delegate.

import UIKit

@_silgen_name("stebe_forward_window_roots")
private func stebeForwardWindowRoots(_ windows: NSArray, _ stage: UIWindow)

@_cdecl("stebe_injected_host_bootstrap")
public func stebeInjectedHostBootstrap() {
    InvisibleCatalystHost.configureHeadlessRuntime()
    InvisibleCatalystHost.installPhoneEnvironment()
    IphoneSystemColourPalette.install(displayScale: 3.0)

    NotificationCenter.default.addObserver(forName: UIScene.willConnectNotification, object: nil, queue: nil) { note in
        let scene = note.object as? UIWindowScene
        MainActor.assumeIsolated {
            guard let scene, !InjectedApplication.hasTakenOver else { return }
            InjectedApplication.hasTakenOver = true
            InvisibleCatalystHost.configureSceneHeadlessState()
            InjectedApplication.holdBackSceneConnection(scene)
            // Wait for the app's own scene connection to finish first. This must not be a main-queue block:
            // the session runs inside it, and nested run loops do not drain the main queue from there, so
            // every `DispatchQueue.main.async` in the app would stall.
            RunLoop.main.perform { MainActor.assumeIsolated { InjectedApplication.takeOver(scene) } }
        }
    }
}

@MainActor
struct InjectedApplication: @preconcurrency StebeApplicationScenarios {
    static var hasTakenOver = false
    private static var scene: UIWindowScene?
    static weak var stageWindow: UIWindow?
    /// UIKit does not retain delegates that it did not create.
    private static var retained: [AnyObject] = []

    let applicationIdentifier = ProcessInfo.processInfo.environment["STEBE_APP_BUNDLE_ID"] ?? "app"
    let applicationDisplayName = (Bundle.main.object(forInfoDictionaryKey: "CFBundleDisplayName") as? String)
        ?? (Bundle.main.object(forInfoDictionaryKey: "CFBundleName") as? String) ?? "App"
    let defaultScenarioIdentifier = "default"

    var scenarios: [StebeScenario] {
        [
            StebeScenario(id: "default", title: "Default Launch", description: "Launched through the app's own delegates.") {
                StebeScenarioSession(rootViewController: { Self.makeRootViewController() })
            }
        ]
    }

    /// The app's own launch: its real delegate and the original `scene(_:willConnectTo:options:)`.
    private static var heldLaunch: (() -> Void)?
    private static var launchDelegate: UIWindowSceneDelegate?

    /// Without this, the app would show its UI once by itself and once more for the first replay. Both would
    /// share the app's singletons, so for example a navigation store would drive two screens at once.
    static func holdBackSceneConnection(_ scene: UIWindowScene) {
        let selector = #selector(UISceneDelegate.scene(_:willConnectTo:options:))
        guard let delegate = scene.delegate as? UIWindowSceneDelegate, scene.session.configuration.storyboard == nil,
              let method = class_getInstanceMethod(type(of: delegate), selector)
        else { return }
        typealias Connect = @convention(c) (AnyObject, Selector, UIScene, UISceneSession, UIScene.ConnectionOptions) -> Void
        let original = method_getImplementation(method)
        let hold: @convention(block) (AnyObject, UIScene, UISceneSession, UIScene.ConnectionOptions) -> Void = { delegate, scene, session, options in
            // Later calls come from `makeRootViewController`, after the original has been restored.
            launchDelegate = delegate as? UIWindowSceneDelegate
            heldLaunch = { unsafeBitCast(original, to: Connect.self)(delegate, selector, scene, session, options) }
        }
        method_setImplementation(method, imp_implementationWithBlock(hold))
        restoreConnection = { method_setImplementation(method, original) }
    }

    private static var restoreConnection: () -> Void = {}

    // Swift 6.4 at `-O` miscompiles the explorer when it specialises it for this concrete type: reading
    // `scenarios` returns freed strings. Without optimisation here, the type stays opaque to the explorer.
    @_optimize(none)
    static func takeOver(_ scene: UIWindowScene) {
        Self.scene = scene
        scene.windows.forEach { $0.isHidden = true }
        HostSession.run(InjectedApplication(), lockedAppearance: "", isInjected: true, in: scene)
    }

    /// Launches the app's UI the way UIKit does and takes the root view controller out of its window.
    private static func makeRootViewController() -> UIViewController {
        guard let scene, let stage = stageWindow else { fatalError("stebe-host: no scene") }
        stebeForwardWindowRoots(NSArray(), stage)
        let existing = Set(scene.windows.map(ObjectIdentifier.init))
        var delegateWindow: UIWindow?
        restoreConnection()
        restoreConnection = {}
        if let launch = heldLaunch {
            heldLaunch = nil
            launch()
            delegateWindow = launchDelegate?.window ?? nil
        } else if let delegateClass = (scene.delegate.map { type(of: $0) as AnyClass }) as? NSObject.Type,
           delegateClass.instancesRespond(to: #selector(UISceneDelegate.scene(_:willConnectTo:options:))) || scene.session.configuration.storyboard != nil,
           let delegate = delegateClass.init() as? UIWindowSceneDelegate,
           let options = class_createInstance(UIScene.ConnectionOptions.self, 0) as? UIScene.ConnectionOptions
        {
            retained.append(delegate)
            // SwiftUI looks up state on its own delegate. App code expects to find its latest one.
            if MountedGraphExplorer.isAppDefined(delegateClass) { scene.delegate = delegate }
            showStoryboard(scene.session.configuration.storyboard, for: delegate as? NSObject)
            delegate.scene?(scene, willConnectTo: scene.session, options: options)
            delegateWindow = delegate.window ?? nil
        } else if let delegateClass = (UIApplication.shared.delegate.map { type(of: $0) as AnyClass }) as? NSObject.Type,
                  let delegate = delegateClass.init() as? UIApplicationDelegate
        {
            if retained.isEmpty, let original = UIApplication.shared.delegate { retained.append(original) }
            retained.append(delegate)
            UIApplication.shared.delegate = delegate
            let name = Bundle.main.object(forInfoDictionaryKey: "UIMainStoryboardFile") as? String
            showStoryboard(name.map { UIStoryboard(name: $0, bundle: nil) }, for: delegate as? NSObject)
            _ = delegate.application?(.shared, didFinishLaunchingWithOptions: nil)
            delegateWindow = delegate.window ?? nil
        }
        let created = scene.windows.filter { !existing.contains(ObjectIdentifier($0)) && $0 !== stage }
        let candidates = [delegateWindow].compactMap { $0 } + created
        guard let window = candidates.first(where: { $0.rootViewController != nil }), let root = window.rootViewController else {
            fputs("stebe-host: the app did not create a window with a root view controller when its scene connected\n", stderr)
            exit(65)
        }
        stage.tintColor = window.tintColor
        HostSession.appearanceLock = ["light", "dark"].first {
            $0 == declaredAppearance || ($0 == "light" ? .light : .dark) == window.overrideUserInterfaceStyle
        } ?? ""
        for window in candidates {
            window.rootViewController = nil
            window.isHidden = true
            window.windowScene = nil
        }
        stebeForwardWindowRoots([window] as NSArray, stage)
        return root
    }

    /// `UIUserInterfaceStyle` in Info.plist.
    private static let declaredAppearance = (Bundle.main.object(forInfoDictionaryKey: "UIUserInterfaceStyle") as? String)?.lowercased()

    /// UIKit shows the main storyboard before it calls the delegate.
    private static func showStoryboard(_ storyboard: UIStoryboard?, for delegate: NSObject?) {
        guard let scene, let root = storyboard?.instantiateInitialViewController() else { return }
        let window = UIWindow(windowScene: scene)
        window.rootViewController = root
        if delegate?.responds(to: NSSelectorFromString("setWindow:")) == true { delegate?.setValue(window, forKey: "window") }
        retained.append(window)
        window.isHidden = false
    }
}

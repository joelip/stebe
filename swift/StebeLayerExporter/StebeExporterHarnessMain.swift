// Mounting, live variant switching and artifact export for the headless Mac Catalyst host.

import Foundation
import Observation
import SwiftUI
import UIKit

@MainActor
@Observable
private final class LiveVariantEnvironmentBox {
    var dynamicTypeSize: DynamicTypeSize = .large
    var colorScheme: ColorScheme = .light
}

private struct LiveVariantEnvironmentHost<Content: View>: View {
    let box: LiveVariantEnvironmentBox
    let content: Content

    var body: some View {
        content
            .environment(\.dynamicTypeSize, box.dynamicTypeSize)
            .environment(\.colorScheme, box.colorScheme)
            .preferredColorScheme(box.colorScheme)
    }
}

@MainActor
final class RenderStage {
    let window: PhoneWindow
    private let exporter = LiveLayerToHtmlFragmentExporter()
    private let outputDirectoryUrl: URL
    private let envBox = LiveVariantEnvironmentBox()

    init(windowScene: UIWindowScene) {
        outputDirectoryUrl = Self.resolveOutputDirectoryUrl()
        do {
            try FileManager.default.createDirectory(at: outputDirectoryUrl, withIntermediateDirectories: true)
        } catch {
            fputs("stebe-layer-exporter: failed to create output dir \(outputDirectoryUrl.path): \(error)\n", stderr)
            exit(1)
        }
        exporter.assetOutputDirectoryUrl = outputDirectoryUrl.appendingPathComponent("assets", isDirectory: true)
        UIView.setAnimationsEnabled(false)
        InvisibleCatalystHost.installPhoneEnvironment()
        window = PhoneWindow(windowScene: windowScene)
        apply(.exploration, propagating: false)
    }

    private static func resolveOutputDirectoryUrl() -> URL {
        let args = CommandLine.arguments
        if let explicit = ProcessInfo.processInfo.environment["STEBE_EXPORT_OUTPUT_DIR"], !explicit.isEmpty {
            return URL(fileURLWithPath: explicit, isDirectory: true)
        }
        if let flagIdx = args.firstIndex(of: "--output-dir"), flagIdx + 1 < args.count {
            return URL(fileURLWithPath: args[flagIdx + 1], isDirectory: true)
        }
        return URL(fileURLWithPath: "/tmp/stebe-layer-export", isDirectory: true)
    }

    func wrapForVariants(_ root: AnyView) -> AnyView {
        AnyView(LiveVariantEnvironmentHost(box: envBox, content: root))
    }

    func settle(quiet: TimeInterval, cap: TimeInterval) {
        MountedGraphExplorer.settleWindowLayout(window, quiet: quiet, cap: cap)
    }

    /// `propagating` pushes the traits into every mounted controller, for switching a live SwiftUI hierarchy.
    func apply(_ variant: RenderVariant, propagating: Bool) {
        let profile = variant.device
        IphoneSystemColourPalette.activeDisplayScale = CGFloat(profile.pixelScale)

        window.frame = CGRect(x: 0, y: 0, width: profile.logicalWidthPt, height: profile.logicalHeightPt)
        InvisibleCatalystHost.setPhoneBounds(width: profile.logicalWidthPt, height: profile.logicalHeightPt)
        window.simulatedSafeAreaInsets = profile.safeAreaInsetsPt.uiEdgeInsets
        window.traitOverrides.userInterfaceIdiom = profile.isIpad ? .pad : .phone
        window.traitOverrides.horizontalSizeClass = profile.isIpad ? .regular : .compact
        window.traitOverrides.verticalSizeClass = .regular
        window.traitOverrides.displayScale = CGFloat(profile.pixelScale)
        window.traitOverrides.activeAppearance = .active
        window.traitOverrides.preferredContentSizeCategory = variant.dynamicType.uiContentSizeCategory
        window.traitOverrides.userInterfaceStyle = variant.appearance.uiInterfaceStyle
        window.overrideUserInterfaceStyle = variant.appearance.uiInterfaceStyle
        window.tintAdjustmentMode = .normal
        InvisibleCatalystHost.applyAppKitAppearance(isDark: variant.appearance == .dark)

        envBox.dynamicTypeSize = variant.dynamicType.swiftUiDynamicTypeSize
        envBox.colorScheme = variant.appearance == .dark ? .dark : .light

        if propagating, let hc = window.rootViewController {
            hc.view.frame = window.bounds
            propagateAppearanceTraitsRecursively(from: hc, style: variant.appearance.uiInterfaceStyle, contentSize: variant.dynamicType.uiContentSizeCategory)
        }
    }

    private func propagateAppearanceTraitsRecursively(
        from vc: UIViewController,
        style: UIUserInterfaceStyle,
        contentSize: UIContentSizeCategory
    ) {
        vc.overrideUserInterfaceStyle = style
        vc.traitOverrides.userInterfaceStyle = style
        vc.traitOverrides.preferredContentSizeCategory = contentSize
        vc.presentationController?.traitOverrides.userInterfaceStyle = style
        vc.viewIfLoaded?.overrideUserInterfaceStyle = style
        vc.viewIfLoaded?.setNeedsLayout()
        for child in vc.children {
            propagateAppearanceTraitsRecursively(from: child, style: style, contentSize: contentSize)
        }
        if let presented = vc.presentedViewController {
            propagateAppearanceTraitsRecursively(from: presented, style: style, contentSize: contentSize)
        }
    }

    /// Exports the mounted hierarchy and writes its artifacts.
    func export(_ job: ScreenRenderJob) -> ExportedScreenArtifactSummary {
        let result = exporter.export(window: window, job: job, expectedSourceTexts: [])
        let stem = job.artifactStem
        let htmlFilename = "\(stem).fragment.html"
        let jsonFilename = "\(stem).element_boxes.json"
        let pngFilename = "\(stem).reference.png"

        let htmlUrl = outputDirectoryUrl.appendingPathComponent(htmlFilename)
        let jsonUrl = outputDirectoryUrl.appendingPathComponent(jsonFilename)
        let pngUrl = outputDirectoryUrl.appendingPathComponent(pngFilename)

        do {
            try Data(result.fragmentHtml.utf8).write(to: htmlUrl, options: .atomic)

            if let pngData = result.referencePngData {
                try pngData.write(to: pngUrl, options: .atomic)
            }

            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
            let jsonData = try encoder.encode(result.elementBoxes)
            try jsonData.write(to: jsonUrl, options: .atomic)

            return ExportedScreenArtifactSummary(
                    screen_site_id: job.screenSiteId,
                    state_id: job.stateId,
                    device_profile_id: job.deviceProfile.profileId,
                    appearance: job.appearance.rawValue,
                    dynamic_type_size: job.dynamicTypePreset.rawValue,
                    scenario_id: job.scenarioId,
                    fragment_html_path: htmlFilename,
                    element_boxes_json_path: jsonFilename,
                    reference_png_path: result.referencePngData != nil ? pngFilename : "",
                    missing_expected_texts: result.missingExpectedTexts,
                    content_hash: result.contentHash,
                    html_byte_count: result.fragmentHtml.utf8.count,
                    element_box_count: result.elementBoxes.elements.count,
                    vector_text_count: result.vectorTextCount,
                    vector_path_count: result.vectorPathCount,
                    gpu_fallback_slice_count: result.gpuFallbackSliceCount,
                    export_duration_ms: result.exportDurationMs
            )
        } catch {
            fputs("stebe-layer-exporter: failed writing artifacts for \(stem): \(error)\n", stderr)
            exit(1)
        }
    }

    /// Writes `render_manifest.json` for runs that do not go through the broker.
    func writeManifest(_ summaries: [ExportedScreenArtifactSummary]) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        try encoder.encode(summaries).write(to: outputDirectoryUrl.appendingPathComponent("render_manifest.json"), options: .atomic)
    }
}

@MainActor
public final class StebeExporterSceneDelegate: UIResponder, UIWindowSceneDelegate {
    public func scene(
        _ scene: UIScene,
        willConnectTo session: UISceneSession,
        options connectionOptions: UIScene.ConnectionOptions
    ) {
        InvisibleCatalystHost.configureSceneHeadlessState()
        guard let windowScene = scene as? UIWindowScene, let start = StebeExporterLauncher.onSceneConnected else {
            fputs("stebe-layer-exporter: expected a UIWindowScene and a launch action\n", stderr)
            exit(1)
        }
        start(windowScene)
    }
}

public final class StebeExporterApplicationDelegate: UIResponder, UIApplicationDelegate {
    public func application(
        _ application: UIApplication,
        configurationForConnecting connectingSceneSession: UISceneSession,
        options: UIScene.ConnectionOptions
    ) -> UISceneConfiguration {
        let configuration = UISceneConfiguration(name: nil, sessionRole: connectingSceneSession.role)
        configuration.delegateClass = StebeExporterSceneDelegate.self
        return configuration
    }
}

public enum StebeExporterLauncher {
    fileprivate nonisolated(unsafe) static var onSceneConnected: (@MainActor (UIWindowScene) -> Void)?

    /// Runs as a broker coordinator or worker, depending on `STEBE_ROLE`.
    public static func launchHost(app: @escaping @MainActor () -> any StebeApplicationScenarios, lockedAppearance: String) -> Never {
        launch { HostSession.run(app(), lockedAppearance: lockedAppearance, in: $0) }
    }

    /// Renders a fixed job list in this process (used by the exporter self-test).
    public static func runHeadlessExport(jobsProvider: @escaping @MainActor () -> [ScreenRenderJob]) -> Never {
        launch { scene in
            let stage = RenderStage(windowScene: scene)
            var summaries: [ExportedScreenArtifactSummary] = []
            for job in jobsProvider() {
                stage.apply(
                    RenderVariant(device: job.deviceProfile, appearance: job.appearance, dynamicType: job.dynamicTypePreset, capturesReferencePng: job.captureReferencePng),
                    propagating: false
                )
                let host = UIHostingController(rootView: stage.wrapForVariants(job.viewBuilder()))
                host.view.frame = stage.window.bounds
                host.view.backgroundColor = .clear
                stage.window.rootViewController = host
                stage.window.makeKeyAndVisible()
                job.afterMountHook?(stage.window)
                stage.settle(quiet: 0.06, cap: max(0.3, job.settleDelaySeconds))
                summaries.append(stage.export(job))
            }
            do {
                try stage.writeManifest(summaries)
            } catch {
                fputs("stebe-layer-exporter: failed writing render_manifest.json: \(error)\n", stderr)
                exit(1)
            }
            print("stebe-layer-exporter: exported \(summaries.count) screen(s)")
            exit(0)
        }
    }

    private static func launch(_ action: @escaping @MainActor (UIWindowScene) -> Void) -> Never {
        onSceneConnected = action
        InvisibleCatalystHost.configureHeadlessRuntime()
        IphoneSystemColourPalette.install(displayScale: 3.0)
        UIApplicationMain(CommandLine.argc, CommandLine.unsafeArgv, nil, NSStringFromClass(StebeExporterApplicationDelegate.self))
        exit(0)
    }
}

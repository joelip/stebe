// The three roles a host process can have: explore as coordinator, or replay and render as a worker.

import SwiftUI
import UIKit

struct RenderVariant: Codable {
    let device: RenderDeviceProfile
    let appearance: RenderAppearanceMode
    let dynamicType: RenderDynamicTypePreset
    let capturesReferencePng: Bool
}

struct RenderRequest: Codable {
    let scenarioId: String
    let screenSiteId: String
    let stateId: String
    let steps: [ReplayStep]
    let variants: [RenderVariant]
    let freshMountPerVariant: Bool
}

@MainActor
enum HostSession {
    /// "light" or "dark" when the injected app forces that mode on its window.
    static var appearanceLock = ""

    /// Ends the process when the session is over.
    static func run(
        _ app: any StebeApplicationScenarios,
        lockedAppearance: String,
        isInjected: Bool = false,
        in scene: UIWindowScene
    ) {
        let stage = RenderStage(windowScene: scene)
        InjectedApplication.stageWindow = stage.window
        if ProcessInfo.processInfo.environment["STEBE_ROLE"] == "worker" {
            serve(app, isInjected: isInjected, on: stage)
        } else {
            explore(app, lockedAppearance: lockedAppearance, isInjected: isInjected, on: stage)
        }
        exit(0)
    }

    private static func explore(
        _ app: any StebeApplicationScenarios,
        lockedAppearance: String,
        isInjected: Bool,
        on stage: RenderStage
    ) {
        var specCount = 0
        // An injected app only reports a locked appearance with its first replay, so look it up per state.
        var currentLock: () -> String = { "" }

        let explorer = MountedGraphExplorer(app: app, usesBroker: true) { spec in
            let lock = lockedAppearance.isEmpty ? currentLock() : lockedAppearance
            let appearances: [RenderAppearanceMode] = RenderAppearanceMode(rawValue: lock).map { [$0] } ?? [.light, .dark]
            let isEntryScreen = specCount == 0
            // UIKit code often resolves colours and fonts once at load time. SwiftUI follows trait changes.
            let freshMountPerVariant = isInjected && spec.isUIKit
            var batches: [[RenderVariant]] = []
            for device in RenderDeviceProfile.rendered {
                var batch: [RenderVariant] = []
                for appearance in appearances {
                    for dynamicType in [RenderDynamicTypePreset.default, .accessibilityLarge] {
                        let isPrimary = device == .primary && appearance == appearances[0] && dynamicType == .default
                        batch.append(RenderVariant(
                            device: device, appearance: appearance, dynamicType: dynamicType,
                            capturesReferencePng: isPrimary || isEntryScreen
                        ))
                    }
                }
                batches += freshMountPerVariant ? batch.map { [$0] } : [batch]
            }
            for (index, variants) in batches.enumerated() {
                // Zero-padded so the broker can sort results into discovery order.
                HostWire.send(HostWire.Envelope(
                    kind: "render",
                    id: String(format: "%05d-%02d", specCount, index),
                    payload: RenderRequest(
                        scenarioId: spec.scenario.scenarioIdentifier, screenSiteId: spec.screenSiteId,
                        stateId: spec.stateId, steps: spec.replaySteps,
                        variants: variants, freshMountPerVariant: freshMountPerVariant
                    )
                ))
            }
            specCount += 1
        }
        currentLock = { [unowned explorer] in explorer.lockedAppearance }
        let output = explorer.explore(in: stage.window)
        HostWire.send(HostWire.Envelope(kind: "manifest", id: "manifest", payload: output.manifest))
    }

    private static func serve(_ app: any StebeApplicationScenarios, isInjected: Bool, on stage: RenderStage) {
        let explorer = MountedGraphExplorer(app: app)
        while let data = HostWire.receive() {
            autoreleasepool { answer(data, app: app, isInjected: isInjected, explorer: explorer, stage: stage) }
        }
    }

    private static func answer(_ data: Data, app: any StebeApplicationScenarios, isInjected: Bool, explorer: MountedGraphExplorer, stage: RenderStage) {
        let decoder = HostWire.decoder
        guard let header = try? decoder.decode(HostWire.Header.self, from: data) else {
            fputs("stebe-host: could not read a broker request\n", stderr)
            exit(70)
        }
        switch header.kind {
        case "replay":
            let envelope = try? decoder.decode(HostWire.Envelope<MountedGraphExplorer.ReplayRequest>.self, from: data)
            stage.apply(.exploration, propagating: false)
            guard let envelope, let request = envelope.payload, var result = explorer.performReplay(request, isLastAttempt: envelope.lastAttempt, in: stage.window) else {
                HostWire.send(HostWire.Envelope<MountedGraphExplorer.ReplayResult>(id: header.id, ok: false, error: "bad replay request"))
                return
            }
            result.appearanceLock = appearanceLock
            // A new process gets one more try. If it diverges too, the explorer reports the control as unstable.
            HostWire.send(HostWire.Envelope(
                id: header.id, ok: result.divergence.isEmpty || envelope.lastAttempt, error: result.divergence,
                retire: !InvisibleCatalystHost.canResetStorage, payload: result
            ))
        case "render":
            guard let envelope = try? decoder.decode(HostWire.Envelope<RenderRequest>.self, from: data),
                  let request = envelope.payload,
                  let scenario = app.scenarios.first(where: { $0.scenarioIdentifier == request.scenarioId })
            else {
                HostWire.send(HostWire.Envelope<[ExportedScreenArtifactSummary]>(id: header.id, ok: false, error: "bad render request"))
                return
            }
            HostWire.send(render(request, isInjected: isInjected, scenario: scenario, explorer: explorer, stage: stage, id: header.id))
        default:
            HostWire.send(HostWire.Envelope<Bool>(id: header.id, ok: false, error: "unknown request \(header.kind)"))
        }
    }

    private static func render(
        _ request: RenderRequest,
        isInjected: Bool,
        scenario: StebeScenario,
        explorer: MountedGraphExplorer,
        stage: RenderStage,
        id: String
    ) -> HostWire.Envelope<[ExportedScreenArtifactSummary]> {
        // Without a mount per variant, all of them come from one mount made with the traits used for exploration.
        let mountVariant = request.freshMountPerVariant
            ? request.variants[0]
            : RenderVariant(device: .primary, appearance: request.variants[0].appearance, dynamicType: .default, capturesReferencePng: false)
        stage.apply(mountVariant, propagating: false)
        let reached = explorer.mountForRender(
            scenario: scenario,
            steps: request.steps,
            wrapRoot: { stage.wrapForVariants($0) },
            in: stage.window
        )

        // Large text can change which headline or button is visible, so only the screen is compared there.
        // An injected SwiftUI screen's name is a guess from its text, and the state ID covers its content.
        let matches = isInjected && !request.freshMountPerVariant && reached.stateId == request.stateId
            || reached.screenSiteId == request.screenSiteId && (reached.stateId == request.stateId || mountVariant.dynamicType != .default || mountVariant.device != .primary)
        // Never export another screen under this state's name.
        if !reached.divergence.isEmpty || !matches {
            let problem = matches ? "" : "expected \(request.screenSiteId)#\(request.stateId) but reached \(reached.screenSiteId)#\(reached.stateId)"
            return HostWire.Envelope(id: id, ok: false, error: [reached.divergence, problem].filter { !$0.isEmpty }.joined(separator: "; "))
        }

        var summaries: [ExportedScreenArtifactSummary] = []
        for variant in request.variants {
            if !request.freshMountPerVariant {
                // The window's traits reach an app's own controllers, except where the app overrides them.
                stage.apply(variant, propagating: !isInjected)
                stage.settle(quiet: isInjected ? 0.03 : 0.006, cap: isInjected ? 0.3 : 0.06)
            }
            autoreleasepool {
                summaries.append(stage.export(ScreenRenderJob(
                    screenSiteId: request.screenSiteId,
                    stateId: request.stateId,
                    scenarioId: request.scenarioId,
                    deviceProfile: variant.device,
                    appearance: variant.appearance,
                    dynamicTypePreset: variant.dynamicType,
                    captureReferencePng: variant.capturesReferencePng,
                    viewBuilder: { AnyView(EmptyView()) }
                )))
            }
        }
        return HostWire.Envelope(id: id, retire: !InvisibleCatalystHost.canResetStorage, payload: summaries)
    }
}

extension RenderVariant {
    static let exploration = RenderVariant(device: .primary, appearance: .light, dynamicType: .default, capturesReferencePng: false)
}

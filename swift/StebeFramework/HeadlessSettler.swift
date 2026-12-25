// Waits for the mounted UI to go idle instead of sleeping for fixed durations.

import Foundation
import QuartzCore
import UIKit

@_silgen_name("stebe_has_running_app_display_link")
private func stebeHasRunningAppDisplayLink() -> Bool

@_silgen_name("stebe_has_running_app_update_link")
private func stebeHasRunningAppUpdateLink() -> Bool

@_silgen_name("stebe_ignore_running_app_display_links")
private func stebeIgnoreRunningAppDisplayLinks()

@MainActor
public enum HeadlessSettler {
    /// Pumps the main run loop until nothing has happened for `quiet` seconds, or `cap` seconds pass.
    /// Finite animations count as activity. Infinite ones (such as Liquid Glass match animations) do not.
    ///
    /// Animations that the app drives with its own `CADisplayLink` or `UIUpdateLink` may take up to `displayLinkCap` seconds.
    /// A link that runs even longer is treated as endless and never waited for again in this process.
    public static func settle(_ window: UIWindow? = nil, quiet: TimeInterval, cap: TimeInterval) {
        let start = CACurrentMediaTime()
        var lastActivity = start
        var linksStopped: TimeInterval = 0
        while true {
            CATransaction.flush()
            let outcome = CFRunLoopRunInMode(.defaultMode, 0.002, true)
            let now = CACurrentMediaTime()
            let needsScreenUpdate = window != nil && stebeHasRunningAppUpdateLink()
            if needsScreenUpdate, let window { forceScreenUpdate(window) }
            let isDrivenByApp = needsScreenUpdate || stebeHasRunningAppDisplayLink()
            if isDrivenByApp, now - start >= max(cap, displayLinkCap) {
                stebeIgnoreRunningAppDisplayLinks()
                return
            }
            if !isDrivenByApp, now - start >= max(cap, linksStopped + quiet) { return }
            if isDrivenByApp {
                lastActivity = now
                linksStopped = now - start
            } else if outcome == .handledSource {
                lastActivity = now
            } else if now - lastActivity >= quiet {
                guard let window, hasFiniteAnimation(window.layer) else { return }
                lastActivity = now
            }
        }
    }

    private static let displayLinkCap: TimeInterval = 3

    private static let updateRenderer: UIGraphicsImageRenderer = {
        let format = UIGraphicsImageRendererFormat()
        format.scale = 1
        return UIGraphicsImageRenderer(size: CGSize(width: 1, height: 1), format: format)
    }()

    /// Snapshotting with `afterScreenUpdates` is the public way to run a full UIKit update cycle.
    private static func forceScreenUpdate(_ window: UIWindow) {
        _ = updateRenderer.image { _ in
            window.drawHierarchy(in: CGRect(x: 0, y: 0, width: 1, height: 1), afterScreenUpdates: true)
        }
    }

    private static func hasFiniteAnimation(_ layer: CALayer) -> Bool {
        for key in layer.animationKeys() ?? [] {
            if let animation = layer.animation(forKey: key),
               animation.duration.isFinite, animation.duration < 60,
               animation.repeatCount.isFinite, animation.repeatCount < 1000,
               !(animation.repeatDuration.isInfinite)
            {
                return true
            }
        }
        return (layer.sublayers ?? []).contains(where: hasFiniteAnimation)
    }
}

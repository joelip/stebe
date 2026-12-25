// UIKit support for `MountedGraphExplorer`: screen names, state identity, alerts, cells and gestures.

import UIKit

/// Implemented by the host's phone-sized window.
@MainActor
public protocol StebeSafeAreaSimulating: AnyObject {
    var simulatedSafeAreaInsets: UIEdgeInsets { get }
}

/// Tells in-place UIKit changes apart (validation text, loaded content, a flipped switch).
///
/// UIKit code has no compile-time branch probes. A state is therefore marked as changed when its view
/// controller's content differs from the content that same instance first showed. Two list rows that open
/// the same detail controller still share a state.
@MainActor
struct UIKitStateIdentity {
    private var firstDigest: [ObjectIdentifier: String] = [:]
    private var retained: [UIViewController] = []
    private(set) var suffix = ""
    private var newest: ObjectIdentifier?

    /// `isRepeat` looks again after a longer wait, so content that arrived late still counts as first content.
    mutating func observe(_ viewController: UIViewController?, isRepeat: Bool = false, digest: (UIViewController) -> String) {
        guard let viewController, MountedGraphExplorer.appDefinedViewControllerName(viewController) != nil else {
            suffix = ""
            return
        }
        let current = digest(viewController)
        let id = ObjectIdentifier(viewController)
        if isRepeat, newest == id { firstDigest[id] = current }
        if let first = firstDigest[id] {
            suffix = first == current ? "" : "|changed:\(current)"
            if !isRepeat { newest = nil }
        } else {
            retained.append(viewController)
            firstDigest[id] = current
            suffix = ""
            newest = id
        }
    }
}

@MainActor
extension MountedGraphExplorer {
    // MARK: - Screen names

    static func isAppDefined(_ type: AnyClass) -> Bool {
        let bundle = Bundle(for: type)
        guard bundle == Bundle.main || bundle.bundlePath.hasPrefix(Bundle.main.bundlePath) else { return false }
        // Generic classes are SwiftUI hosting controllers, and StebeKit may be linked into the app binary.
        let name = NSStringFromClass(type)
        return !name.hasPrefix("_TtG") && !name.hasPrefix("StebeKit.")
    }

    static func appDefinedViewControllerName(_ vc: UIViewController) -> String? {
        if let alert = vc as? UIAlertController {
            return alert.preferredStyle == .alert ? "Alert" : "ActionSheet"
        }
        guard !(vc is UINavigationController), !(vc is UITabBarController), !(vc is UISplitViewController),
              isAppDefined(type(of: vc))
        else { return nil }
        return String(describing: type(of: vc))
    }

    // MARK: - State content

    /// Text and control values outside list cells. Digits are normalised so counters do not create endless states.
    func uikitContentDigest(of vc: UIViewController, in window: UIWindow) -> String {
        guard let root = vc.viewIfLoaded else { return "" }
        var parts: [String] = []
        func walk(_ view: UIView) {
            guard !view.isHidden, view.alpha > 0.01 else { return }
            switch view {
            case is UITableViewCell, is UICollectionViewCell:
                return
            case let table as UITableView:
                parts.append("list:\(table.visibleCells.isEmpty ? "empty" : "filled")")
            case let collection as UICollectionView:
                parts.append("list:\(collection.visibleCells.isEmpty ? "empty" : "filled")")
            case let label as UILabel:
                let text = String((label.text ?? "").map { $0.isNumber ? "#" : $0 })
                if !text.isEmpty { parts.append(text) }
            case let toggle as UISwitch:
                parts.append("switch:\(toggle.isOn)")
            case let spinner as UIActivityIndicatorView where spinner.isAnimating:
                parts.append("spinner")
            default:
                break
            }
            view.subviews.forEach(walk)
        }
        walk(root)
        return parts.joined(separator: "\u{1F}")
    }

    // MARK: - Alerts

    func alertCandidates(_ alert: UIAlertController, in window: UIWindow) -> [CandidateInteraction] {
        alert.actions.enumerated().compactMap { index, action in
            guard action.isEnabled else { return nil }
            let title = action.title ?? "Action \(index + 1)"
            return CandidateInteraction(
                step: .invokeAlertAction(index: index, title: title),
                nodeId: "alert-action-\(index)",
                actionKey: "alert.\(index).\(title)",
                humanLabel: title,
                frame: alert.view.convert(alert.view.bounds, to: window),
                kindHint: action.style == .cancel ? "NAVIGATION_TRANSITION_KIND_DISMISS" : "",
                verificationSource: "verified_alert_action",
                requiresScroll: false,
                foldedSiblingCount: 0
            )
        }
    }

    static func invokeAlertAction(_ alert: UIAlertController, index: Int, title: String) -> Bool {
        let action = alert.actions.first { $0.title == title }
            ?? (alert.actions.indices.contains(index) ? alert.actions[index] : nil)
        guard let action else { return false }
        // UIKit dismisses the alert before it calls the handler, and handlers may present something else.
        alert.presentingViewController?.dismiss(animated: false)
        HeadlessSettler.settle(quiet: 0.004, cap: 0.05)
        typealias Handler = @convention(block) (UIAlertAction) -> Void
        guard action.responds(to: NSSelectorFromString("handler")),
              let handler = action.value(forKey: "handler")
        else { return true }
        unsafeBitCast(handler as AnyObject, to: Handler.self)(action)
        return true
    }

    // MARK: - List cells

    static func selectableLists(in root: UIView) -> [UIScrollView] {
        findViews(ofType: UIScrollView.self, in: root).filter { list in
            guard !list.isHidden, list.alpha > 0.01 else { return false }
            if let table = list as? UITableView {
                return table.allowsSelection && (
                    table.delegate?.responds(to: #selector(UITableViewDelegate.tableView(_:didSelectRowAt:))) == true
                        || table.delegate?.responds(to: #selector(UITableViewDelegate.tableView(_:performPrimaryActionForRowAt:))) == true
                        || table.visibleCells.contains { selectionSegue(of: $0) != nil }
                )
            }
            if let collection = list as? UICollectionView {
                return collection.allowsSelection && (
                    collection.delegate?.responds(to: #selector(UICollectionViewDelegate.collectionView(_:didSelectItemAt:))) == true
                        || collection.delegate?.responds(to: #selector(UICollectionViewDelegate.collectionView(_:performPrimaryActionForItemAt:))) == true
                        || collection.visibleCells.contains { selectionSegue(of: $0) != nil }
                )
            }
            return false
        }
    }

    /// The storyboard segue that UIKit performs when the user selects this cell.
    private static func selectionSegue(of cell: UIView) -> NSObject? {
        guard cell.responds(to: NSSelectorFromString("selectionSegueTemplate")) else { return nil }
        return cell.value(forKey: "selectionSegueTemplate") as? NSObject
    }

    private static func performSelectionSegue(of cell: UIView?) {
        let perform = NSSelectorFromString("perform:")
        guard let cell, let segue = selectionSegue(of: cell), segue.responds(to: perform) else { return }
        _ = segue.perform(perform, with: cell)
    }

    /// Window frames of cells that `cellCandidates` handles, so the accessibility pass can skip them.
    static func selectableCellFrames(in root: UIView, window: UIWindow) -> [CGRect] {
        selectableLists(in: root).flatMap { list -> [CGRect] in
            let cells: [UIView] = (list as? UITableView)?.visibleCells ?? (list as? UICollectionView)?.visibleCells ?? []
            return cells.map { $0.convert($0.bounds, to: window) }
        }
    }

    /// Rows often lead to different screens, so several per section are tried and only the rest are folded.
    func cellCandidates(in root: UIView, window: UIWindow) -> [CandidateInteraction] {
        let perSectionLimit = 6
        var candidates: [CandidateInteraction] = []
        for (listIndex, list) in Self.selectableLists(in: root).enumerated() {
            let table = list as? UITableView
            let collection = list as? UICollectionView
            let sections = table?.numberOfSections ?? collection?.numberOfSections ?? 0
            for section in 0..<min(sections, 12) {
                let count = table?.numberOfRows(inSection: section) ?? collection?.numberOfItems(inSection: section) ?? 0
                let tried = min(count, perSectionLimit)
                for item in 0..<tried {
                    let path = IndexPath(item: item, section: section)
                    if let table, table.delegate?.responds(to: #selector(UITableViewDelegate.tableView(_:shouldHighlightRowAt:))) == true,
                       table.delegate?.tableView?(table, shouldHighlightRowAt: path) == false { continue }
                    if let collection, collection.delegate?.responds(to: #selector(UICollectionViewDelegate.collectionView(_:shouldSelectItemAt:))) == true,
                       collection.delegate?.collectionView?(collection, shouldSelectItemAt: path) == false { continue }
                    let cell: UIView? = table?.cellForRow(at: path) ?? collection?.cellForItem(at: path)
                    let rect = table?.rectForRow(at: path) ?? collection?.layoutAttributesForItem(at: path)?.frame ?? .zero
                    let frame = list.convert(rect, to: window)
                    let label = Self.firstText(in: cell) ?? "Row \(section + 1).\(item + 1)"
                    candidates.append(
                        CandidateInteraction(
                            step: .selectCell(listIndex: listIndex, section: section, item: item, label: label),
                            nodeId: "cell-\(listIndex)-\(section)-\(item)",
                            actionKey: "cell.\(listIndex).\(section).\(item)",
                            humanLabel: label,
                            frame: frame,
                            kindHint: "",
                            verificationSource: "verified_cell_selection",
                            requiresScroll: !window.bounds.intersects(frame),
                            foldedSiblingCount: item == tried - 1 ? count - tried : 0
                        )
                    )
                }
            }
        }
        return candidates
    }

    static func selectCell(listIndex: Int, section: Int, item: Int, in root: UIView, window: UIWindow) -> Bool {
        let lists = selectableLists(in: root)
        guard lists.indices.contains(listIndex) else { return false }
        let path = IndexPath(item: item, section: section)
        if let table = lists[listIndex] as? UITableView {
            guard section < table.numberOfSections, item < table.numberOfRows(inSection: section) else { return false }
            if table.cellForRow(at: path) == nil {
                table.scrollToRow(at: path, at: .middle, animated: false)
                settleWindowLayout(window, quiet: 0.004, cap: 0.05)
            }
            var target = path
            if table.delegate?.responds(to: #selector(UITableViewDelegate.tableView(_:willSelectRowAt:))) == true {
                guard let allowed = table.delegate?.tableView?(table, willSelectRowAt: path) else { return true }
                target = allowed
            }
            table.selectRow(at: target, animated: false, scrollPosition: .none)
            table.delegate?.tableView?(table, didSelectRowAt: target)
            table.delegate?.tableView?(table, performPrimaryActionForRowAt: target)
            performSelectionSegue(of: table.cellForRow(at: target))
            return true
        } else if let collection = lists[listIndex] as? UICollectionView {
            guard section < collection.numberOfSections, item < collection.numberOfItems(inSection: section) else { return false }
            if collection.cellForItem(at: path) == nil {
                collection.scrollToItem(at: path, at: [.centeredVertically, .centeredHorizontally], animated: false)
                settleWindowLayout(window, quiet: 0.004, cap: 0.05)
            }
            collection.selectItem(at: path, animated: false, scrollPosition: [])
            collection.delegate?.collectionView?(collection, didSelectItemAt: path)
            collection.delegate?.collectionView?(collection, performPrimaryActionForItemAt: path)
            performSelectionSegue(of: collection.cellForItem(at: path))
            return true
        }
        return false
    }

    // MARK: - Gestures, custom controls and inputs

    /// Finds views with app-attached tap handling, and reports controls that are not exercised.
    func gestureCandidates(
        in root: UIView,
        window: UIWindow,
        covered: [CGRect]
    ) -> (candidates: [CandidateInteraction], unverified: [UnverifiedControlNotice]) {
        var candidates: [CandidateInteraction] = []
        var unverified: [UnverifiedControlNotice] = []
        var seenNotices = Set<String>()
        // One notice per recognizer type, because lists often add the same gesture to every row.
        var gestureOrder: [String] = []
        var gestureViews: [String: [UIView]] = [:]

        func notice(_ kind: String, _ view: UIView, _ what: String, _ reason: String) {
            let label = "\(what) on \(Self.name(of: view))"
            guard seenNotices.insert(label).inserted else { return }
            unverified.append(UnverifiedControlNotice(
                kind: kind, label: label, reason: reason,
                frame: view.convert(view.bounds, to: window), filePath: "", line: 0
            ))
        }

        var tapped = Set<ObjectIdentifier>()
        func tap(_ view: UIView) {
            // A view can have several tap recognizers, and a control can have both kinds of handling.
            guard tapped.insert(ObjectIdentifier(view)).inserted else { return }
            let frame = view.convert(view.bounds, to: window).intersection(window.bounds)
            let point = CGPoint(x: frame.midX, y: frame.midY)
            guard !frame.isNull, frame.width >= 10, frame.height >= 10, candidates.count < 12,
                  !covered.contains(where: { $0.insetBy(dx: -2, dy: -2).contains(point) }),
                  let hit = window.hitTest(point, with: nil), hit.isDescendant(of: view)
            else { return }
            let label = Self.name(of: view)
            let key = "tap.\(label).\(Int(point.x)).\(Int(point.y))"
            guard !candidates.contains(where: { $0.actionKey == key }) else { return }
            candidates.append(CandidateInteraction(
                step: .tapNormalizedForegroundPoint(
                    nx: Double(point.x / window.bounds.width), ny: Double(point.y / window.bounds.height),
                    label: label, scrollToBottomFirst: false
                ),
                nodeId: "tap-\(candidates.count + 1)",
                actionKey: key,
                humanLabel: label, frame: frame, kindHint: "",
                verificationSource: "verified_mounted_tap", requiresScroll: false, foldedSiblingCount: 0
            ))
        }

        func walk(_ view: UIView) {
            guard !view.isHidden, view.alpha > 0.01, view.isUserInteractionEnabled else { return }
            switch view {
            case is UISlider, is UIDatePicker, is UIPickerView, is UIColorWell:
                notice("uikit_input", view, "Value input", "Changing this value is not simulated.")
                return
            case is UITextField, is UISearchBar:
                notice("uikit_input", view, "Text input", "Typing is not simulated.")
                return
            case let text as UITextView where text.isEditable:
                notice("uikit_input", view, "Text input", "Typing is not simulated.")
                return
            case let table as UITableView:
                let swipe = #selector(UITableViewDelegate.tableView(_:trailingSwipeActionsConfigurationForRowAt:))
                if table.delegate?.responds(to: swipe) == true {
                    notice("swipe_actions", view, "Swipe actions", "Row swipe actions are not simulated.")
                }
            default:
                break
            }
            if Self.canHaveAppGestures(view) {
                for recognizer in view.gestureRecognizers ?? [] where recognizer.isEnabled {
                    let recognizerName = String(describing: type(of: recognizer))
                    if type(of: recognizer) == UITapGestureRecognizer.self {
                        tap(view)
                    } else if !recognizerName.hasPrefix("_"), !(view is UIScrollView && recognizerName.hasPrefix("UIScrollView")) {
                        if gestureViews[recognizerName] == nil { gestureOrder.append(recognizerName) }
                        gestureViews[recognizerName, default: []].append(view)
                    }
                }
                if Self.handlesTouchUp(view) { tap(view) }
            }
            view.subviews.forEach(walk)
        }
        walk(root)
        for recognizerName in gestureOrder {
            let views = gestureViews[recognizerName] ?? []
            let others = views.count > 1 ? " (and \(views.count - 1) more views)" : ""
            notice("uikit_gesture", views[0], recognizerName, "Only taps are simulated, so states behind this gesture are not explored\(others).")
        }
        return (candidates, unverified)
    }

    private static func canHaveAppGestures(_ view: UIView) -> Bool {
        [UIView.self, UIImageView.self, UILabel.self, UIStackView.self].contains { type(of: view) == $0 } || isAppDefined(type(of: view))
    }

    private static func handlesTouchUp(_ view: UIView) -> Bool {
        guard let control = view as? UIControl else { return false }
        return !control.allControlEvents.intersection([.touchUpInside, .primaryActionTriggered]).isEmpty
    }

    private static func handlesTap(_ view: UIView) -> Bool {
        canHaveAppGestures(view) && (handlesTouchUp(view)
            || (view.gestureRecognizers ?? []).contains { $0.isEnabled && type(of: $0) == UITapGestureRecognizer.self })
    }

    /// The menu that a tap on this button opens, if a tap does nothing else.
    static func primaryMenu(of object: NSObject) -> UIMenu? {
        if let button = object as? UIButton { return button.showsMenuAsPrimaryAction ? button.menu : nil }
        // The private button view of a bar button item.
        let sender = NSSelectorFromString("_preferredSender")
        guard object is UIControl, object.responds(to: sender),
              let item = object.perform(sender)?.takeUnretainedValue() as? UIBarButtonItem,
              item.action == nil, item.primaryAction == nil
        else { return nil }
        return item.menu
    }

    static let closureHandler = "closure"

    /// The methods a control calls when tapped. Buttons with the same handler lead to the same kind of screen.
    static func handlerSignature(of object: NSObject) -> String? {
        guard let control = object as? UIControl else { return nil }
        var selectors: [String] = []
        var hasClosure = false
        control.enumerateEventHandlers { action, targetAction, event, _ in
            guard !event.intersection([.touchUpInside, .primaryActionTriggered]).isEmpty else { return }
            if action != nil { hasClosure = true }
            if let targetAction { selectors.append(NSStringFromSelector(targetAction.1)) }
        }
        return hasClosure ? closureHandler : selectors.sorted().joined(separator: ",")
    }

    static func isTapTarget(at point: CGPoint, named label: String, in window: UIWindow) -> Bool {
        var view = window.hitTest(point, with: nil)
        while let current = view {
            if handlesTap(current), name(of: current) == label { return true }
            view = current.superview
        }
        return false
    }

    /// The centre of the closest tappable view with this name that is on screen and not covered.
    static func tapTarget(named label: String, near point: CGPoint, in root: UIView, window: UIWindow) -> CGPoint? {
        findViews(ofType: UIView.self, in: root)
            .filter { handlesTap($0) && name(of: $0) == label }
            .compactMap { view -> CGPoint? in
                let frame = view.convert(view.bounds, to: window).intersection(window.bounds)
                let centre = CGPoint(x: frame.midX, y: frame.midY)
                guard !frame.isNull, window.hitTest(centre, with: nil)?.isDescendant(of: view) == true else { return nil }
                return centre
            }
            .min { hypot($0.x - point.x, $0.y - point.y) < hypot($1.x - point.x, $1.y - point.y) }
    }

    private static func name(of view: UIView) -> String {
        if let label = view.accessibilityLabel, !label.isEmpty { return label }
        if let identifier = view.accessibilityIdentifier, !identifier.isEmpty { return identifier }
        return firstText(in: view) ?? String(describing: type(of: view))
    }

    private static func firstText(in view: UIView?) -> String? {
        guard let view, !view.isHidden else { return nil }
        if let text = (view as? UILabel)?.text?.trimmingCharacters(in: .whitespacesAndNewlines), !text.isEmpty {
            return String(text.prefix(42))
        }
        for child in view.subviews {
            if let text = firstText(in: child) { return text }
        }
        return nil
    }
}

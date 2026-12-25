---
name: stebe
description: Compile an iOS SwiftUI or UIKit app or Xcode project into a simulator-free visual app tree, vector HTML/PNG screen contact sheets, and component blast-radius maps. Use whenever editing, reviewing, or verifying iOS SwiftUI or UIKit screens, flows, Dark Mode, Dynamic Type, or shared component changes.
---

# Stebe

Stebe gives you and the person you work with a truthful, always-in-sync visual overview of a SwiftUI iOS app without booting an iOS Simulator. It instruments a staged copy of the app's Swift source with SwiftSyntax, mounts the real SwiftUI views headlessly on macOS via Mac Catalyst and a CoreText Dynamic Type interposer, explores concrete transitions, and emits:

- `.stebe-out/renders/all_screens_contact_sheet.png` and per-screen `.html.png` renders across two sizes of the simulated device (`iphone-17-pro` and `iphone-12-mini`, or with `--device ipad`, `ipad-pro-11` and `ipad-pro-13-landscape`; iPad-only apps use iPad by default), Light and Dark appearance, and Dynamic Type (`default`, `accessibility_large`), so you can visually inspect every screen you touched before handing work back.
- `.stebe-out/application_screen_graph.pb` and `.stebe-out/renders/*.fragment.html`, consumed by the decoupled live-syncing spatial App Tree viewer (`stebe serve`).
- Plain-text structural maps and blast-radius reports (`stebe map` and `stebe impact <Symbol>`), explicitly marking unreached screens, closed menus, custom gestures, and `UIViewRepresentable` wrappers as `unverified` rather than guessing.

## Commands

Run `stebe` from your shell against an `.xcodeproj` (classic `project.pbxproj` or Xcode 27 `project.xcproj`), an inner `project.xcproj` file, or a directory of SwiftUI files:

- `stebe build <App.xcodeproj>` compiles the bundle, renders all variants headlessly in a few seconds (~200 MB RAM, no Simulator), and writes `.stebe-out/renders/all_screens_contact_sheet.png`.
- `stebe xcode-phase [<App.xcodeproj>]` checks the Swift source hash in under 50 ms and rebuilds only when Swift files changed; add it as a post-build Run Script phase in Xcode so the bundle never drifts out of sync with the app.
- `stebe map <App.xcodeproj>` prints all regions, mounted and unmounted screens, verified transitions, shared components reused across two or more screens, and unverified boundaries.
- `stebe impact <App.xcodeproj> <ViewOrSymbol>` reports every screen and flow affected by changing a shared SwiftUI component, copy constant, or design token.
- `stebe serve <App.xcodeproj> --listen 0.0.0.0:7890` serves the live-reloading App Tree web viewer and watches Swift files for edits.

## Engines

`--engine auto` is the default. It compiles SwiftUI apps directly (`swiftui`) and builds UIKit apps, workspaces and everything else with `xcodebuild` (`xcode`). Use `--scheme <name>` if a project has several schemes. If a build stops because Swift macros are not trusted, ask the person before you pass `--xcodebuild-arg -skipMacroValidation`: it runs that macro code without checks.

Read the unverified boundaries in `stebe map` before you say a flow works. `system_screen` is a system view Stebe can't draw, and `crashed_transition` means the app crashed or hung twice at that control. That can be a real bug in the app or a limit of Stebe. Set `STEBE_TIMINGS=1` to see what a slow build spends its time on.

## Typed sample scenarios (optional)

An untouched `@main App` with a zero-argument `WindowGroup` root builds automatically with zero Stebe imports. When an app needs rich deterministic sample data (such as a populated account alongside a fresh-install empty state) without adding wrappers to production views, add a small `Scenarios.swift` file conforming to `StebeApplicationScenarios` (guarded or placed beside the `.xcodeproj`; see `examples/Trailbook/TrailbookScenarios.swift`).

## Working well with Stebe

Before changing a shared SwiftUI view or token, check `stebe impact` so you see every caller screen and flow it touches, including unmounted screens declared in source. After editing SwiftUI layout or styling, run `stebe build` and read the rendered PNGs in `.stebe-out/renders/` (including Dark Mode, `iphone-12-mini`, and `accessibility_large`) with your image viewer tool to verify typography, truncation, contrast, and hit-targets with your own eyes.

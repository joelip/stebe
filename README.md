# Stebe

**Always-in-sync App Tree and simulator-free visual compiler for SwiftUI and UIKit.**

> This is a fork of [joshp123/stebe](https://github.com/joshp123/stebe) that adds UIKit and iPad support and rebuilds about 8 times faster. See [what's different](#whats-different-in-this-fork).

Point `stebe` at an iOS SwiftUI or UIKit `.xcodeproj` or `.xcworkspace` (both classic `project.pbxproj` and Xcode 27 `project.xcproj` formats work out of the box). Without booting an iOS Simulator or wrapping your views in custom components, it mounts your real screens headlessly on macOS, explores concrete navigation and state transitions, and outputs a live-reloading spatial App Tree, Retina PNG contact sheets, vector HTML fragments, and component blast-radius maps.

macOS on Apple Silicon · Xcode (iPhoneOS SDK) · MIT licence

![Trailbook App Tree in Stebe](docs/trailbook-app-tree.png)

## What's different in this fork

The fork starts from upstream v0.1.1. The commands and the viewer work the same way.

| | Upstream v0.1.1 | This fork |
| --- | --- | --- |
| **UI frameworks** | SwiftUI | SwiftUI and UIKit |
| **Projects** | `.xcodeproj` that Stebe can compile itself | Also `.xcworkspace`, storyboards, Objective-C and anything else `xcodebuild` can build ([engines](#uikit-apps-and-build-engines)) |
| **Devices** | iPhone 17 Pro and 12 mini | Also iPad Pro 11-inch and 13-inch ([`--device`](#iphone-and-ipad)) |
| **Rebuild after an edit** | 55.8 s | 7.0 s |
| **Rebuild with no change** | 49.0 s | 5.5 s |
| **HTML compared with the real render** | 2.5% average difference | 0.8% average difference |

The numbers are for the bundled Trailbook app on an M5 Ultra with 30 cores. Stebe now explores and renders in several processes at once, so fewer cores mean a smaller gain.

Other changes:

- **Sandbox:** macOS itself now keeps your app away from your Mac's files, preferences and network. Upstream redirects those calls inside the app's process, which some code can get around.
- **Crashes:** a crash or hang in your app is reported at the control that caused it, and the build carries on.
- **Missing renders:** screens that could not be rendered are listed as warnings and in `stebe map`.
- **Live rebuilds:** `stebe serve` also rebuilds after changes to assets, strings, storyboards and Objective-C files.
- **Blast radius:** `stebe impact` follows a change in a method to every screen that uses its type.

There are no prebuilt releases of this fork, so [build it from source](#install-one-prompt).

## Why

Designing and building iOS apps with coding agents usually forces a bad choice:

- **Mocking in HTML/CSS or external canvases** gives you a fast board of screens, but none of it is your Swift code, native iOS controls, or real data, and it drifts out of sync as soon as you edit the app.
- **Booting an iOS Simulator** renders the real app, but costs 2 to 7 GB of RAM per simulator, takes tens of seconds per loop, and only shows one screen and one state at a time.

Stebe compiles your app against the iPhoneOS SDK, retags the Mach-O binary to run headlessly under Mac Catalyst (~200 MB RAM, no Simulator) with a CoreText Dynamic Type interposer, and compiles a self-contained Protobuf + vector HTML bundle alongside every build.

![Trailbook App Tree in Dark Mode](docs/trailbook-app-tree-dark.png)

## Install (one prompt)

Paste this into Claude Code, Codex, T3 Code, or any coding agent on your Mac:

```text
Install this fork of Stebe from https://github.com/joelip/stebe. Build `./cmd/stebe` from source with Go, place `stebe` on my PATH, and install `SKILL.md` into my agent skills directory. Do not use the upstream releases: they do not contain this work. Show me what you will add or change before changing anything.
```

### Manual install

Clone the fork, then build it with Go 1.24+ into a folder on your `PATH`:

```bash
git clone https://github.com/joelip/stebe
cd stebe
go build -o ~/.local/bin/stebe ./cmd/stebe
```

`stebe` embeds both the Swift compiler/exporter runtime and the web viewer into a single standalone binary.

## Quickstart

Try it on the bundled `Trailbook` sample Xcode project, or point it straight at your own `.xcodeproj`:

```bash
# Build Protobuf graph, vector HTML fragments, and Retina PNG contact sheet
stebe build examples/Trailbook/Trailbook.xcodeproj

# Launch the live-reloading App Tree web viewer (watches Swift files for edits)
stebe serve examples/Trailbook/Trailbook.xcodeproj --listen 0.0.0.0:7890

# Print the plain-text screen, transition, and shared-component map for agents
stebe map examples/Trailbook/Trailbook.xcodeproj

# Check every screen and user flow affected before editing a shared component
stebe impact examples/Trailbook/Trailbook.xcodeproj ElevationSparkline
```

## iPhone and iPad

Each build simulates one kind of device:

| `--device` | Renders |
| --- | --- |
| `iphone` | iPhone 17 Pro and iPhone 12 mini, portrait |
| `ipad` | iPad Pro 11-inch in portrait and iPad Pro 13-inch in landscape |

`--device auto`, the default, picks iPad for apps that only run on iPad and iPhone for all others. For an app that runs on both, build twice with separate output folders, because a build replaces what is in its folder:

```bash
stebe build MyApp.xcodeproj --out out/iphone
stebe build MyApp.xcodeproj --device ipad --out out/ipad
```

Stebe explores the app at the first size of each row and repeats the same steps at the second. Split View, Stage Manager, keyboard shortcuts, the pointer and Apple Pencil are not simulated.

## UIKit apps and build engines

Stebe has two ways to build your app. `--engine auto`, the default, picks one.

| Engine | What it does | Used by `auto` for |
| --- | --- | --- |
| `swiftui` | Compiles your Swift sources directly into a Stebe host. Fastest after an edit. Tracks which source branches were hit. | SwiftUI apps and apps with typed scenarios. Falls back to `xcode` if the sources don't compile this way. |
| `xcode` | Builds your target with `xcodebuild`, then loads Stebe into the built app. Works with UIKit, storyboards, Objective-C, packages and frameworks. | UIKit apps, workspaces, and any build that passes `--scheme`, `--configuration` or `--xcodebuild-arg`. |

```bash
stebe build MyApp.xcworkspace --scheme MyApp
stebe build MyApp.xcodeproj --engine xcode --xcodebuild-arg -skipMacroValidation
```

`-skipMacroValidation` runs the Swift macros in your packages without asking. Pass it only if you trust them.

The first `xcode` build compiles a support library, which takes about 15 seconds, and builds your whole app. Later builds reuse both from `~/Library/Caches/stebe`. You can delete that folder at any time.

For UIKit, Stebe taps buttons, bar buttons, tab bars, table and collection view cells, switches, segmented controls, alerts and button menus. Typing, sliders, pickers, swipe actions and custom gestures are listed as unverified. Branch coverage and component reuse are only tracked for SwiftUI views.

### Settings

| Variable | Effect |
| --- | --- |
| `STEBE_TIMINGS=1` | Prints how long each build stage took. |
| `STEBE_WORKERS=<n>` | Sets the number of host processes. Lower it if you run out of memory. |
| `STEBE_FRESH_HOSTS=1` | Starts a new process for every step. Slower. Use it to check whether reuse changes a result. |
| `STEBE_NO_HOST_SANDBOX=1` | Turns off the sandbox that keeps your app away from your Mac's files and preferences. Your app can then change them, so avoid this unless hosts can't start without it. |

## Keeping the App Tree locked to Xcode builds

Add a post-build **Run Script** phase in Xcode (with *User Script Sandboxing* disabled for that script phase):

```bash
if command -v stebe >/dev/null 2>&1; then
  stebe xcode-phase "$PROJECT_FILE_PATH"
fi
```

`stebe xcode-phase` hashes your Swift sources in under 50 ms on clean builds, atomically regenerates `.stebe-out/` when Swift code changes, and marks any open `stebe serve` viewer out of sync immediately if a build fails.

## Typed sample scenarios (zero view wrappers)

An untouched `@main App` with a zero-argument `WindowGroup` root builds out of the box with zero Stebe imports.

To render multiple deterministic data states (for example, a populated account and an empty first-launch state) without touching production views, drop a small `Scenarios.swift` file next to your `.xcodeproj`:

```swift
import SwiftUI

struct TrailbookScenarios: StebeApplicationScenarios {
    var applicationIdentifier: String { "dev.stebe.trailbook" }
    var applicationDisplayName: String { "Trailbook" }
    var defaultScenarioIdentifier: String { "alpine-season" }

    var scenarios: [StebeScenario] {
        [
            StebeScenario(
                id: "alpine-season",
                title: "Alpine Season (3 Routes & Pack)",
                exploreTransitions: true,
                makeSession: {
                    StebeScenarioSession(
                        rootView: { TrailbookRootView(store: .alpineSeasonSample()) }
                    )
                }
            ),
            StebeScenario(
                id: "first-launch",
                title: "First Launch (Empty)",
                exploreTransitions: true,
                makeSession: {
                    StebeScenarioSession(
                        rootView: { TrailbookRootView(store: .emptyFirstLaunchSample()) }
                    )
                }
            ),
        ]
    }
}
```

## Honest coverage boundaries

Stebe distinguishes three things on every build:

1. **What exists in source:** SwiftUI screens, presentation modifiers (`.sheet`, `.fullScreenCover`, `NavigationLink`), conditional view branches, and shared components extracted with `SwiftSyntax`.
2. **What rendered:** Concrete screen states mounted and exported at two sizes of the simulated device (`iphone-17-pro` and `iphone-12-mini`, or `ipad-pro-11` and `ipad-pro-13-landscape`), Light and Dark mode, and `100%` / `AX1` Dynamic Type.
3. **What transitioned:** Verified edges observed by executing real controls and comparing before/after view trees and AST branch signatures.

Screens declared in Swift source that no scenario mounted, closed top-bar menus, custom `DragGesture` interactions, and imperative `UIViewRepresentable` wrappers are surfaced explicitly under **Unmounted** and **Unverified** rather than guessed.

Other limits:

- **System screens** such as share sheets, photo pickers and mail are reported as `system_screen`, not drawn.
- **Crashes and hangs** in your app are reported as `crashed_transition` after a second try. A few very deeply nested SwiftUI views overflow the stack in Stebe although they work on a device.
- **Objective-C exceptions** raised in a tap handler are swallowed by macOS, so the control looks as if it did nothing.
- **Glass effects** are approximated in the HTML, so popovers can look slightly different from a device.
- **Storyboards, string catalogs, Core Data models and Metal files** are not compiled by the `swiftui` engine. Pass `--engine xcode` if your app needs them.
- **Timers, network calls and other asynchronous work** can make the number of states and transitions vary a little between builds.

## Requirements

- **macOS on Apple Silicon (`arm64`)**
- **Xcode** with the iPhoneOS SDK installed (`xcode-select -p`)
- **Google Chrome or Chromium** (optional; used during `stebe build` to rasterise `.fragment.html` files into PNG proofs and `.stebe-out/renders/all_screens_contact_sheet.png`)

## Licence

MIT. See [LICENSE](LICENSE) and [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

Stebe was created by [@jjpcodes](https://x.com/jjpcodes). Problems with UIKit, iPad or the `xcode` engine come from this fork, so please don't report them upstream.

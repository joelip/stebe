package builder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/joshp123/stebe/internal/analyzer"
	"github.com/joshp123/stebe/internal/hostpool"
	"github.com/joshp123/stebe/internal/xcodehost"
)

// Engine names how the app under export is compiled.
type Engine string

const (
	// EngineAuto uses EngineSwiftUI for SwiftUI apps it can compile and EngineXcode for everything else.
	EngineAuto Engine = "auto"
	// EngineSwiftUI compiles an instrumented copy of the sources, which adds view, button and branch identity.
	EngineSwiftUI Engine = "swiftui"
	// EngineXcode builds with xcodebuild and injects StebeKit. It supports UIKit and any project Xcode can build.
	EngineXcode Engine = "xcode"
)

// HostOptions selects and configures the engine that compiles the app.
type HostOptions struct {
	Engine         Engine
	Scheme         string
	Configuration  string
	XcodebuildArgs []string
	Device         Device
}

func (o HostOptions) validate() error {
	if err := o.Device.validate(); err != nil {
		return err
	}
	switch o.Engine {
	case "", EngineAuto, EngineXcode:
		return nil
	case EngineSwiftUI:
		if o.Scheme != "" || o.Configuration != "" || len(o.XcodebuildArgs) > 0 {
			return errors.New("--scheme, --configuration and --xcodebuild-arg need --engine xcode")
		}
		return nil
	}
	return fmt.Errorf("unknown engine %q (use auto, swiftui or xcode)", o.Engine)
}

// publishedStatus reads build_status.json of an earlier build.
func publishedStatus(absOutDir string) (status ExternalBuildStatusFile, ok bool) {
	raw, err := os.ReadFile(filepath.Join(absOutDir, "build_status.json"))
	return status, err == nil && json.Unmarshal(raw, &status) == nil && status.Status == "ok"
}

// WasBuiltWith reports whether the published output came from the same engine options.
func WasBuiltWith(absOutDir string, host HostOptions) bool {
	status, ok := publishedStatus(absOutDir)
	return ok && status.HostOptions != nil && reflect.DeepEqual(*status.HostOptions, host)
}

// PublishedWarnings returns the warnings of the build that made the published output.
func PublishedWarnings(absOutDir string) []string {
	status, _ := publishedStatus(absOutDir)
	return status.Warnings
}

const exportTimeout = 15 * time.Minute

// exportApp builds a host, explores and renders the app, and writes `derived_runtime_manifest.json` and
// `renders/render_manifest.json` into stagingDir.
func exportApp(opts BuildApplicationOptions, absAppDir, stagingDir, astPath string, res *BuildApplicationResult, timer *stageTimer) error {
	ctx, cancel := context.WithTimeout(opts.context(), exportTimeout)
	defer cancel()

	spec, canFallBack, err := buildHost(ctx, opts, absAppDir, stagingDir, astPath, res)
	if err != nil {
		return err
	}
	timer.done("build app host")
	if spec == nil {
		return nil // A custom exporter script did all the work.
	}
	defer os.RemoveAll(filepath.Join(stagingDir, "host"))

	rendersDir := filepath.Join(stagingDir, "renders")
	device := useDevice(spec, opts.Host.Device, res)
	run, err := hostpool.Run(ctx, hostpool.Options{Host: *spec, RendersDir: rendersDir, AstReportPath: astPath})
	if err != nil && canFallBack && ctx.Err() == nil {
		res.Warnings = append(res.Warnings, "the app did not run with the swiftui engine, so xcodebuild was used; pass --engine xcode to skip the first attempt: "+firstErrorLine(err))
		for _, dir := range []string{rendersDir, filepath.Join(stagingDir, "host")} {
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(rendersDir, 0o755); err != nil {
			return err
		}
		swiftUIErr := err
		if spec, err = buildXcodeHost(ctx, opts, absAppDir, stagingDir, res); err != nil {
			return errors.Join(swiftUIErr, err)
		}
		device = useDevice(spec, opts.Host.Device, res)
		run, err = hostpool.Run(ctx, hostpool.Options{Host: *spec, RendersDir: rendersDir, AstReportPath: astPath})
	}
	if err != nil {
		return err
	}
	timer.done("explore and render")
	manifest, err := addToManifest(run.RuntimeManifest, device, run.Failures)
	if err != nil {
		return err
	}
	for _, f := range run.Failures {
		res.Warnings = append(res.Warnings, f.String())
	}
	if err := os.WriteFile(filepath.Join(stagingDir, "derived_runtime_manifest.json"), manifest, 0o644); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(run.RenderSummaries, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(rendersDir, "render_manifest.json"), raw, 0o644)
}

// useDevice makes the hosts of `spec` simulate the requested device, or the one the app is made for.
func useDevice(spec *hostpool.HostSpec, requested Device, res *BuildApplicationResult) Device {
	device := requested.resolve(spec.DeviceFamilies)
	if spec.Environment == nil {
		spec.Environment = map[string]string{}
	}
	spec.Environment["STEBE_DEVICE"] = string(device)
	res.Device = device
	res.AlsoRunsOnIpad = device == DeviceIphone && slices.Contains(spec.DeviceFamilies, 2)
	return device
}

// addToManifest records the device, and lists missing renders as unverified so that the graph and the map do
// not look complete.
func addToManifest(manifest json.RawMessage, device Device, failures []hostpool.RenderFailure) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(manifest, &fields); err != nil {
		return nil, fmt.Errorf("parse runtime manifest: %w", err)
	}
	fields["device"], _ = json.Marshal(device)
	if len(failures) == 0 {
		return json.Marshal(fields)
	}
	var sites []json.RawMessage
	if err := json.Unmarshal(fields["unverifiedSites"], &sites); err != nil {
		return nil, fmt.Errorf("parse runtime manifest: %w", err)
	}
	for i, f := range failures {
		site, err := json.Marshal(analyzer.RuntimeUnverifiedSiteRecord{
			UnverifiedID:   fmt.Sprintf("unv-render-%d", i+1),
			ScreenSiteID:   f.ScreenSiteID,
			StateID:        f.StateID,
			UnverifiedKind: "render_failed",
			ControlLabel:   f.StateID + " (" + f.Variants + ")",
			Reason:         f.Reason,
		})
		if err != nil {
			return nil, err
		}
		sites = append(sites, site)
	}
	var err error
	if fields["unverifiedSites"], err = json.Marshal(sites); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

// buildHost also reports whether the xcode engine can still take over if the host does not run.
func buildHost(ctx context.Context, opts BuildApplicationOptions, absAppDir, stagingDir, astPath string, res *BuildApplicationResult) (*hostpool.HostSpec, bool, error) {
	engine := opts.Host.Engine
	fallback := false
	if engine == "" || engine == EngineAuto {
		engine, fallback = chooseEngine(opts, absAppDir)
	}
	if engine == EngineSwiftUI {
		spec, err := buildSwiftUIHost(ctx, opts, absAppDir, stagingDir, astPath, res)
		if err == nil || !fallback {
			res.Engine = EngineSwiftUI
			return spec, fallback, err
		}
		res.Warnings = append(res.Warnings, "the swiftui engine could not compile this app, so xcodebuild was used; pass --engine xcode to skip the first attempt: "+firstErrorLine(err))
	}
	spec, err := buildXcodeHost(ctx, opts, absAppDir, stagingDir, res)
	return spec, false, err
}

func buildXcodeHost(ctx context.Context, opts BuildApplicationOptions, absAppDir, stagingDir string, res *BuildApplicationResult) (*hostpool.HostSpec, error) {
	res.Engine = EngineXcode
	if _, hasScenarios := scanSources(absAppDir); hasScenarios {
		res.Warnings = append(res.Warnings, "StebeApplicationScenarios only works with the swiftui engine, so only the default launch was explored")
	}
	kitScript := analyzer.ResolveRepoScriptPath(absAppDir, filepath.Join("swift", "StebeLayerExporter", "build_kit.sh"))
	if kitScript == "" {
		return nil, errors.New("swift/StebeLayerExporter/build_kit.sh not found")
	}
	return xcodehost.Build(ctx, xcodehost.Options{
		Target:        absAppDir,
		Scheme:        opts.Host.Scheme,
		Configuration: opts.Host.Configuration,
		ExtraArgs:     opts.Host.XcodebuildArgs,
		KitScript:     kitScript,
		StageDir:      filepath.Join(stagingDir, "host"),
	})
}

var swiftUIAppRe = regexp.MustCompile(`@main\s+(?:@\w+(?:\([^)]*\))?\s+|public\s+|final\s+)*struct\s+\w+\s*:[^{]*\bApp\b`)

var scenariosRe = regexp.MustCompile(`(?:struct|class|extension)\s+\w+\s*:[^{]*\bStebeApplicationScenarios\b`)

// chooseEngine also reports whether the xcode engine can take over when the SwiftUI engine fails.
func chooseEngine(opts BuildApplicationOptions, absAppDir string) (Engine, bool) {
	if opts.ExporterScriptPath != "" {
		return EngineSwiftUI, false
	}
	if _, err := xcodehost.FindContainer(absAppDir); err != nil {
		return EngineSwiftUI, false
	}
	if filepath.Ext(absAppDir) == ".xcworkspace" || opts.Host.Scheme != "" || opts.Host.Configuration != "" || len(opts.Host.XcodebuildArgs) > 0 {
		return EngineXcode, false
	}
	if isSwiftUI, hasScenarios := scanSources(absAppDir); isSwiftUI || hasScenarios {
		return EngineSwiftUI, true
	}
	return EngineXcode, false
}

func scanSources(absAppDir string) (isSwiftUI, hasScenarios bool) {
	_ = analyzer.WalkApplicationSwiftFiles(absAppDir, func(path string) error {
		if raw, err := os.ReadFile(path); err == nil {
			isSwiftUI = isSwiftUI || swiftUIAppRe.Match(raw)
			hasScenarios = hasScenarios || scenariosRe.Match(raw)
		}
		if isSwiftUI && hasScenarios {
			return filepath.SkipAll
		}
		return nil
	})
	return isSwiftUI, hasScenarios
}

// buildSwiftUIHost runs `run_exporter.sh`, or the script given with `--exporter`. A script that writes no
// `host.json` must write the runtime and render manifests itself.
func buildSwiftUIHost(ctx context.Context, opts BuildApplicationOptions, absAppDir, stagingDir, astPath string, res *BuildApplicationResult) (*hostpool.HostSpec, error) {
	script := opts.ExporterScriptPath
	if script == "" {
		script = analyzer.ResolveRepoScriptPath(absAppDir, filepath.Join("swift", "StebeLayerExporter", "run_exporter.sh"))
	}
	if script == "" {
		return nil, fmt.Errorf("StebeLayerExporter script (swift/StebeLayerExporter/run_exporter.sh) not found; pass --skip-render for static-only AST output")
	}
	if _, err := os.Stat(script); err != nil {
		return nil, fmt.Errorf("StebeLayerExporter script %q not found: %w", script, err)
	}
	cmd := exec.CommandContext(ctx, script, absAppDir, stagingDir)
	cmd.Env = append(os.Environ(), "STEBE_AST_REPORT_PATH="+astPath)
	out, err := cmd.CombinedOutput()
	res.ExporterInvoked = true
	res.ExporterOutput = string(out)
	if err != nil {
		return nil, fmt.Errorf("StebeLayerExporter failed (%s): %w\n%s", script, err, out)
	}

	hostPath := filepath.Join(stagingDir, "host.json")
	raw, err := os.ReadFile(hostPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer os.Remove(hostPath)
	var spec hostpool.HostSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, fmt.Errorf("parse host.json: %w", err)
	}
	return &spec, nil
}

func firstErrorLine(err error) string {
	lines := strings.Split(err.Error(), "\n")
	for _, l := range lines {
		if strings.Contains(l, "error:") {
			return strings.TrimSpace(l)
		}
	}
	return lines[len(lines)-1]
}

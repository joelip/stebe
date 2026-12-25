package builder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/joshp123/stebe/internal/analyzer"
	"github.com/joshp123/stebe/internal/hostpool"
)

// publishedStatus reads build_status.json of an earlier build.
func publishedStatus(absOutDir string) (status ExternalBuildStatusFile, ok bool) {
	raw, err := os.ReadFile(filepath.Join(absOutDir, "build_status.json"))
	return status, err == nil && json.Unmarshal(raw, &status) == nil && status.Status == "ok"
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

	spec, err := buildSwiftUIHost(ctx, opts, absAppDir, stagingDir, astPath, res)
	if err != nil {
		return err
	}
	timer.done("build app host")
	if spec == nil {
		return nil // A custom exporter script did all the work.
	}
	defer os.RemoveAll(filepath.Join(stagingDir, "host"))

	rendersDir := filepath.Join(stagingDir, "renders")
	run, err := hostpool.Run(ctx, hostpool.Options{Host: *spec, RendersDir: rendersDir, AstReportPath: astPath})
	if err != nil {
		return err
	}
	timer.done("explore and render")
	manifest, err := addToManifest(run.RuntimeManifest, run.Failures)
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

// addToManifest lists missing renders as unverified so that the graph and the map do not look complete.
func addToManifest(manifest json.RawMessage, failures []hostpool.RenderFailure) (json.RawMessage, error) {
	if len(failures) == 0 {
		return manifest, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(manifest, &fields); err != nil {
		return nil, fmt.Errorf("parse runtime manifest: %w", err)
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

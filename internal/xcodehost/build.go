// Package xcodehost builds any iOS app with `xcodebuild` and turns the result into a Catalyst host.
//
// Unlike `run_exporter.sh`, it does not recompile or instrument the sources. Everything Xcode can build
// works: workspaces, remote packages, macros, Objective-C, Metal, storyboards and xcconfig files.
// StebeKit is injected at launch, so an incremental build costs only what Xcode needs for the edit.
package xcodehost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/joshp123/stebe/internal/hostpool"
)

// Options configures an xcodebuild engine run.
type Options struct {
	// Target is an .xcworkspace, an .xcodeproj, a file inside an .xcodeproj, or a directory with one.
	Target        string
	Scheme        string
	Configuration string
	// ExtraArgs are passed to xcodebuild unchanged.
	ExtraArgs []string
	// KitScript is `swift/StebeLayerExporter/build_kit.sh`.
	KitScript string
	// StageDir is an empty directory for the converted bundle.
	StageDir string
}

// InsideBuildEnv marks nested builds, so a `stebe xcode-phase` build phase does not start another one.
const InsideBuildEnv = "STEBE_INSIDE_XCODEBUILD"

// FindContainer returns the workspace or project to build. Workspaces win, because a project that belongs
// to one often cannot be built alone.
func FindContainer(target string) (string, error) {
	target, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	if base := filepath.Base(target); base == "project.pbxproj" || base == "project.xcproj" {
		target = filepath.Dir(target)
	}
	switch filepath.Ext(target) {
	case ".xcworkspace", ".xcodeproj":
		if _, err := os.Stat(target); err != nil {
			return "", err
		}
		return target, nil
	}
	for _, pattern := range []string{"*.xcworkspace", "*.xcodeproj"} {
		matches, _ := filepath.Glob(filepath.Join(target, pattern))
		if len(matches) == 1 {
			return matches[0], nil
		}
		if len(matches) > 1 {
			return "", fmt.Errorf("%s contains several %s bundles; pass one of them: %s", target, pattern, strings.Join(matches, ", "))
		}
	}
	return "", fmt.Errorf("no .xcworkspace or .xcodeproj in %s", target)
}

// Build compiles the app and returns a launchable host.
func Build(ctx context.Context, opts Options) (*hostpool.HostSpec, error) {
	container, err := FindContainer(opts.Target)
	if err != nil {
		return nil, err
	}
	schemeHint := strings.TrimSuffix(filepath.Base(container), filepath.Ext(container))
	container = workspaceFor(container)
	derivedData, err := derivedDataPath(container)
	if err != nil {
		return nil, err
	}
	// Two builds in one DerivedData folder fail, and one could replace the app while the other copies it.
	unlock, err := lockFile(ctx, derivedData+".lock")
	if err != nil {
		return nil, err
	}
	defer unlock()
	if opts.Configuration == "" {
		opts.Configuration = "Debug"
	}

	// The kit only takes time after Stebe or Xcode changes, so build it alongside the app.
	type kitResult struct {
		dir string
		err error
	}
	kit := make(chan kitResult, 1)
	go func() {
		out, err := exec.CommandContext(ctx, opts.KitScript).Output()
		if err != nil {
			err = fmt.Errorf("build StebeKit: %w\n%s", err, exitStderr(err))
		}
		kit <- kitResult{strings.TrimSpace(string(out)), err}
	}()

	app, err := buildApp(ctx, container, schemeHint, derivedData, opts)
	k := <-kit
	if err := errors.Join(err, k.err); err != nil {
		return nil, err
	}
	executable, bundleID, err := stageApp(app, filepath.Join(opts.StageDir, "Host.app"))
	if err != nil {
		return nil, fmt.Errorf("convert %s to a Catalyst host: %w", filepath.Base(app), err)
	}
	return &hostpool.HostSpec{
		Executable:      executable,
		InsertLibraries: []string{filepath.Join(k.dir, "run", "Interposer.dylib"), filepath.Join(k.dir, "run", "libStebeKit.dylib")},
		Environment: map[string]string{
			"STEBE_INJECTED":      "1",
			"STEBE_APP_BUNDLE_ID": bundleID,
		},
		DeviceFamilies: deviceFamilies(app),
	}, nil
}

func deviceFamilies(app string) (families []int) {
	info, err := readPlist(filepath.Join(app, "Info.plist"))
	if err != nil {
		return nil
	}
	values, _ := info["UIDeviceFamily"].([]any)
	for _, v := range values {
		if f, ok := v.(float64); ok {
			families = append(families, int(f))
		}
	}
	return families
}

// workspaceFor returns the workspace next to a project that includes it, because such a project often depends
// on other projects in that workspace. It returns the container unchanged when there is no single such workspace.
func workspaceFor(container string) string {
	if filepath.Ext(container) != ".xcodeproj" {
		return container
	}
	workspaces, _ := filepath.Glob(filepath.Join(filepath.Dir(container), "*.xcworkspace"))
	var matches []string
	for _, w := range workspaces {
		if slices.Contains(workspaceProjects(w), container) {
			matches = append(matches, w)
		}
	}
	if len(matches) == 1 {
		return matches[0]
	}
	return container
}

var projectRefRe = regexp.MustCompile(`location\s*=\s*"(\w+):([^"]*\.xcodeproj)"`)

func workspaceProjects(workspace string) []string {
	raw, err := os.ReadFile(filepath.Join(workspace, "contents.xcworkspacedata"))
	if err != nil {
		return nil
	}
	var projects []string
	for _, m := range projectRefRe.FindAllStringSubmatch(string(raw), -1) {
		path := html.UnescapeString(m[2])
		if m[1] != "absolute" {
			path = filepath.Join(filepath.Dir(workspace), path)
		}
		projects = append(projects, filepath.Clean(path))
	}
	return projects
}

func derivedDataPath(container string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(container))
	name := strings.TrimSuffix(filepath.Base(container), filepath.Ext(container))
	return filepath.Join(cache, "stebe", "xcode", name+"-"+hex.EncodeToString(sum[:])[:10]), nil
}

func lockFile(ctx context.Context, path string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("wait for another stebe build of this project: %w", ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func buildApp(ctx context.Context, container, schemeHint, derivedData string, opts Options) (string, error) {
	product := ""
	if opts.Scheme == "" {
		scheme, err := findAppScheme(ctx, container, schemeHint)
		if err != nil {
			return "", err
		}
		opts.Scheme, product = scheme.name, scheme.product
	} else {
		for _, s := range savedAppSchemes(container) {
			if s.name == opts.Scheme {
				product = s.product
			}
		}
	}

	args := append(containerArgs(container),
		"-scheme", opts.Scheme,
		"-configuration", opts.Configuration,
		"-destination", "generic/platform=iOS",
		"-derivedDataPath", derivedData,
	)
	args = append(args, opts.ExtraArgs...)
	args = append(args,
		"CODE_SIGNING_ALLOWED=NO",
		"COMPILER_INDEX_STORE_ENABLE=NO",
		// The debug dylib would hide the app's entry point from the retagged executable.
		"ENABLE_DEBUG_DYLIB=NO",
	)
	cmd := exec.CommandContext(ctx, "xcodebuild", append([]string{"-quiet", "build"}, args...)...)
	cmd.Env = xcodebuildEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		hint := ""
		if bytes.Contains(out, []byte("must be enabled before it can be used")) {
			hint = "\nIf you trust these macros, enable them in Xcode or pass --xcodebuild-arg -skipMacroValidation."
		}
		return "", fmt.Errorf("xcodebuild failed for scheme %s in %s: %w\n%s%s", opts.Scheme, container, err, errorLines(out), hint)
	}

	products := filepath.Join(derivedData, "Build", "Products", opts.Configuration+"-iphoneos")
	if product != "" {
		if app := filepath.Join(products, product); isDir(app) {
			return app, nil
		}
	}
	return productFromSettings(ctx, args, opts.Scheme)
}

// productFromSettings asks Xcode which app a scheme builds. It takes seconds, and is only needed when no
// scheme file names the app. DerivedData can hold apps of other schemes, so guessing would be wrong.
func productFromSettings(ctx context.Context, args []string, scheme string) (string, error) {
	cmd := exec.CommandContext(ctx, "xcodebuild", append([]string{"-showBuildSettings", "-json"}, args...)...)
	cmd.Env = xcodebuildEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("read build settings of scheme %s: %w\n%s", scheme, err, exitStderr(err))
	}
	var targets []struct {
		Settings map[string]string `json:"buildSettings"`
	}
	if i := bytes.IndexByte(out, '['); i > 0 {
		out = out[i:]
	}
	if err := json.Unmarshal(out, &targets); err != nil {
		return "", fmt.Errorf("read build settings of scheme %s: %w", scheme, err)
	}
	var apps []string
	for _, t := range targets {
		app := filepath.Join(t.Settings["TARGET_BUILD_DIR"], t.Settings["FULL_PRODUCT_NAME"])
		if t.Settings["PRODUCT_TYPE"] == "com.apple.product-type.application" && isDir(app) {
			apps = append(apps, app)
		}
	}
	if len(apps) != 1 {
		return "", fmt.Errorf("scheme %s builds %d iOS apps; pass --scheme with a scheme that builds one", scheme, len(apps))
	}
	return apps[0], nil
}

type appScheme struct{ name, product string }

// savedAppSchemes reads scheme files directly, because `xcodebuild -list` takes seconds on large workspaces.
func savedAppSchemes(container string) []appScheme {
	containers := []string{container}
	if filepath.Ext(container) == ".xcworkspace" {
		containers = append(containers, workspaceProjects(container)...)
	}
	var schemes []appScheme
	for _, c := range containers {
		for _, pattern := range []string{"xcshareddata/xcschemes/*.xcscheme", "xcuserdata/*/xcschemes/*.xcscheme"} {
			files, _ := filepath.Glob(filepath.Join(c, pattern))
			sort.Strings(files)
			for _, f := range files {
				if product := launchedApp(f); product != "" {
					schemes = append(schemes, appScheme{strings.TrimSuffix(filepath.Base(f), ".xcscheme"), product})
				}
			}
		}
	}
	return schemes
}

// findAppScheme prefers the scheme called base, which is the name of the container the user gave.
func findAppScheme(ctx context.Context, container, base string) (appScheme, error) {
	schemes := savedAppSchemes(container)
	for _, s := range schemes {
		if s.name == base {
			return s, nil
		}
	}
	if len(schemes) == 1 {
		return schemes[0], nil
	}
	if len(schemes) > 1 {
		var names []string
		for _, s := range schemes {
			names = append(names, s.name)
		}
		return appScheme{}, fmt.Errorf("%s has several app schemes; pass --scheme with one of: %s", filepath.Base(container), strings.Join(names, ", "))
	}

	// Xcode generates schemes on demand when none are saved.
	cmd := exec.CommandContext(ctx, "xcodebuild", append([]string{"-list", "-json"}, containerArgs(container)...)...)
	cmd.Env = xcodebuildEnv()
	out, err := cmd.Output()
	if err != nil {
		return appScheme{}, fmt.Errorf("list schemes in %s: %w\n%s", container, err, exitStderr(err))
	}
	type listing struct {
		Schemes []string `json:"schemes"`
	}
	var list struct{ Project, Workspace listing }
	if i := bytes.IndexByte(out, '{'); i > 0 {
		out = out[i:]
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return appScheme{}, fmt.Errorf("list schemes in %s: %w", container, err)
	}
	names := append(list.Project.Schemes, list.Workspace.Schemes...)
	for _, n := range names {
		if n == base {
			return appScheme{name: n}, nil
		}
	}
	if len(names) == 1 {
		return appScheme{name: names[0]}, nil
	}
	return appScheme{}, fmt.Errorf("could not choose a scheme in %s; pass --scheme with one of: %s", filepath.Base(container), strings.Join(names, ", "))
}

func launchedApp(schemePath string) string {
	raw, err := os.ReadFile(schemePath)
	if err != nil {
		return ""
	}
	var scheme struct {
		Launch struct {
			Runnable struct {
				Product struct {
					Name string `xml:"BuildableName,attr"`
				} `xml:"BuildableReference"`
			} `xml:"BuildableProductRunnable"`
		} `xml:"LaunchAction"`
	}
	if xml.Unmarshal(raw, &scheme) != nil || filepath.Ext(scheme.Launch.Runnable.Product.Name) != ".app" {
		return ""
	}
	return scheme.Launch.Runnable.Product.Name
}

func containerArgs(container string) []string {
	if filepath.Ext(container) == ".xcworkspace" {
		return []string{"-workspace", container}
	}
	return []string{"-project", container}
}

// xcodebuildEnv drops the build settings Xcode exports to script phases. A nested xcodebuild would
// otherwise pick up the outer build's SDK, architecture and output paths.
func xcodebuildEnv() []string {
	marker := InsideBuildEnv + "=1"
	if os.Getenv("XCODE_VERSION_ACTUAL") == "" {
		return append(os.Environ(), marker)
	}
	env := []string{marker}
	for _, k := range []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "DEVELOPER_DIR", "SSH_AUTH_SOCK"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func errorLines(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var picked []string
	for _, l := range lines {
		if strings.Contains(l, "error:") {
			picked = append(picked, l)
		}
	}
	if len(picked) == 0 {
		picked = lines[max(0, len(lines)-30):]
	}
	return strings.Join(picked[:min(len(picked), 30)], "\n")
}

func exitStderr(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return strings.TrimSpace(string(exit.Stderr))
	}
	return ""
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

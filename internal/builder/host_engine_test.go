package builder

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/joshp123/stebe/internal/hostpool"
)

func TestChooseEngine(t *testing.T) {
	dir := func(source string) string {
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, "App.swift"), []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(d, "Shop.xcodeproj"), 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}
	swiftUI := dir("import SwiftUI\n@main\nstruct ShopApp: App {\n  var body: some Scene { WindowGroup { Text(\"x\") } }\n}\n")
	uikit := dir("import UIKit\n@main\nclass AppDelegate: UIResponder, UIApplicationDelegate {}\n")
	for name, c := range map[string]struct {
		dir  string
		host HostOptions
		want Engine
	}{
		"SwiftUI app":        {swiftUI, HostOptions{}, EngineSwiftUI},
		"UIKit app":          {uikit, HostOptions{Engine: EngineAuto}, EngineXcode},
		"scheme needs Xcode": {swiftUI, HostOptions{Scheme: "Shop"}, EngineXcode},
		"no Xcode project":   {t.TempDir(), HostOptions{}, EngineSwiftUI},
	} {
		if got, _ := chooseEngine(BuildApplicationOptions{Host: c.host}, c.dir); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

func TestHostOptionsValidate(t *testing.T) {
	if (HostOptions{Engine: "gradle"}).validate() == nil || (HostOptions{Engine: EngineSwiftUI, Scheme: "A"}).validate() == nil {
		t.Error("expected errors")
	}
	if err := (HostOptions{Engine: EngineXcode, Scheme: "A"}).validate(); err != nil {
		t.Error(err)
	}
}

func TestRenderFailuresAreListedAsUnverified(t *testing.T) {
	out, err := addToManifest(json.RawMessage(`{"unverifiedSites":[],"other":1}`), DeviceIpad, []hostpool.RenderFailure{{ScreenSiteID: "home", StateID: "empty", Reason: "crashed"}})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Other           int
		UnverifiedSites []struct{ ScreenSiteId, StateId, UnverifiedKind, Reason string }
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.Other != 1 || len(got.UnverifiedSites) != 1 || got.UnverifiedSites[0].UnverifiedKind != "render_failed" || got.UnverifiedSites[0].ScreenSiteId != "home" {
		t.Errorf("manifest = %s", out)
	}
}

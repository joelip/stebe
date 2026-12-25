package builder

import (
	"encoding/json"
	"testing"

	"github.com/joshp123/stebe/internal/hostpool"
)

func TestRenderFailuresAreListedAsUnverified(t *testing.T) {
	out, err := addToManifest(json.RawMessage(`{"unverifiedSites":[],"other":1}`), []hostpool.RenderFailure{{ScreenSiteID: "home", StateID: "empty", Reason: "crashed"}})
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

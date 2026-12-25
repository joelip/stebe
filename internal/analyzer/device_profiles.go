package analyzer

import stebev1 "github.com/joshp123/stebe/gen/go/stebev1"

// deviceProfiles describes what `RenderDeviceProfile.rendered` in LiveLayerToHtmlFragmentExporter.swift
// renders. The first profile is the one that was explored.
func deviceProfiles(simulatesIpad bool) []*stebev1.DeviceHardwareProfile {
	profile := func(id, name string, width, height, scale, corner, top, bottom float64, cutout string) *stebev1.DeviceHardwareProfile {
		return &stebev1.DeviceHardwareProfile{
			ProfileId:        id,
			DisplayName:      name,
			LogicalWidthPt:   width,
			LogicalHeightPt:  height,
			PixelScale:       scale,
			CornerRadiusPt:   corner,
			SafeAreaInsetsPt: &stebev1.EdgeInsetsPoints{Top: top, Bottom: bottom},
			TopCutoutKind:    cutout,
		}
	}
	if simulatesIpad {
		return []*stebev1.DeviceHardwareProfile{
			profile("ipad-pro-11", "iPad Pro 11-inch", 834, 1210, 2, 30, 32, 20, "none"),
			profile("ipad-pro-13-landscape", "iPad Pro 13-inch, landscape", 1376, 1032, 2, 30, 32, 20, "none"),
		}
	}
	return []*stebev1.DeviceHardwareProfile{
		profile("iphone-17-pro", "iPhone 17 Pro", 402, 874, 3, 55, 62, 34, "dynamic_island"),
		profile("iphone-12-mini", "iPhone 12 mini", 375, 812, 3, 44, 50, 34, "notch"),
	}
}

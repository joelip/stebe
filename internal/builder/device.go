package builder

import (
	"fmt"
	"slices"
)

// Device is the kind of device a build simulates. Its idiom decides which layout an app shows, so one build
// explores either the iPhone or the iPad app.
type Device string

const (
	// DeviceAuto is DeviceIpad for apps that only run on iPad and DeviceIphone for all others.
	DeviceAuto   Device = "auto"
	DeviceIphone Device = "iphone"
	DeviceIpad   Device = "ipad"
)

func (d Device) validate() error {
	switch d {
	case "", DeviceAuto, DeviceIphone, DeviceIpad:
		return nil
	}
	return fmt.Errorf("unknown device %q (use auto, iphone or ipad)", d)
}

// resolve picks a device for an app with these TARGETED_DEVICE_FAMILY values: 1 is iPhone and 2 is iPad.
func (d Device) resolve(families []int) Device {
	if d == DeviceIphone || d == DeviceIpad {
		return d
	}
	if slices.Contains(families, 2) && !slices.Contains(families, 1) {
		return DeviceIpad
	}
	return DeviceIphone
}

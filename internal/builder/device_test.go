package builder

import "testing"

func TestDeviceResolve(t *testing.T) {
	for _, c := range []struct {
		device   Device
		families []int
		want     Device
	}{
		{"", nil, DeviceIphone},
		{DeviceAuto, []int{1}, DeviceIphone},
		{DeviceAuto, []int{1, 2}, DeviceIphone},
		{DeviceAuto, []int{2}, DeviceIpad},
		{DeviceAuto, []int{2, 7}, DeviceIpad},
		{DeviceIpad, []int{1}, DeviceIpad},
		{DeviceIphone, []int{2}, DeviceIphone},
	} {
		if got := c.device.resolve(c.families); got != c.want {
			t.Errorf("%q.resolve(%v) = %q, want %q", c.device, c.families, got, c.want)
		}
	}
	if (HostOptions{Device: "watch"}).validate() == nil {
		t.Error("an unknown device was accepted")
	}
}

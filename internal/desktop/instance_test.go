package desktop

import "testing"

func TestInstanceIDIsStablePerInstallation(t *testing.T) {
	prod := "/Users/a/Library/Application Support/Lunar"
	dev := "/Users/a/Library/Application Support/Lunar Dev"
	fixture := "/tmp/lunar-x/data.catalog"
	if InstanceID(prod) != InstanceID(prod) || len(InstanceID(prod)) != 30 {
		t.Error("the key is not stable")
	}
	seen := map[string]string{}
	for _, in := range []string{prod, dev, fixture, "/tmp/lunar-y/data.catalog"} {
		if other, dup := seen[InstanceID(in)]; dup {
			t.Errorf("%q and %q share a key", in, other)
		}
		seen[InstanceID(in)] = in
	}
}

//go:build darwin && desktop && (!fixture || !fixturehidden)

package desktop

const HiddenFixture = false

func PrepareFixture() error { return nil }

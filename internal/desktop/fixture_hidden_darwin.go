//go:build darwin && desktop && fixture && fixturehidden

package desktop

/*
#include <stdbool.h>
bool lunarPrepareHiddenFixture(void);
*/
import "C"

import "errors"

const HiddenFixture = true

func PrepareFixture() error {
	if !C.lunarPrepareHiddenFixture() {
		return errors.New("could not arm hidden fixture safeguards")
	}
	return nil
}

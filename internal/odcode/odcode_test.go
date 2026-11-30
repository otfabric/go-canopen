// SPDX-License-Identifier: MIT

package odcode

import "testing"

func TestRuns(t *testing.T) {
	if !Runs(nil, 0x2000, 0, true) {
		t.Error("without an answer an access is assumed to run the application's code")
	}
	defer Set(nil)
	Set(func(_ any, index uint16, sub uint8, write bool) bool { return index == 0x2000 && sub == 1 && write })
	if !Runs(nil, 0x2000, 1, true) || Runs(nil, 0x2000, 1, false) {
		t.Error("the answer installed is not used")
	}
}

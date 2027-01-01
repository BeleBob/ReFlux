//go:build !linux && !darwin

package main

import "os"

// enableRaw has no raw mode on this platform (Windows stub): the menu still
// runs with a real terminal's key input, falling back to cooked keys.
func enableRaw(*os.File) (func(), bool) {
	return func() {}, false
}

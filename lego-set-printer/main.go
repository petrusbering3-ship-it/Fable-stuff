// LEGO Set Printer: type a set number, get 3D print files for every brick in it.
package main

import (
	"os"
	"runtime/debug"
)

func main() {
	debug.SetGCPercent(40)           // use less memory, at the cost of a little speed
	debug.SetMemoryLimit(2500 << 20) // tidy up harder above 2.5 GB
	dir, out := dataFolder(), outputFolder()
	if v := os.Getenv("LEGOSETPRINTER_DATA"); v != "" { // used for testing
		dir = v
	}
	if v := os.Getenv("LEGOSETPRINTER_OUT"); v != "" {
		out = v
	}
	if err := run(dir, out, openWindow); err != nil {
		showError(err.Error())
		os.Exit(1)
	}
}

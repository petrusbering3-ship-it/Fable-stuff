//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// This version only exists so the app can be tested on Linux.

func dataFolder() string {
	d, _ := os.UserCacheDir()
	return filepath.Join(d, "LegoSetPrinter")
}
func outputFolder() string {
	d, _ := os.UserHomeDir()
	return filepath.Join(d, "LEGO Set Printer")
}
func openWindow(url string) error                   { fmt.Println(url); return nil }
func openFolder(dir string) error                   { return nil }
func findBambu() string                             { return os.Getenv("LEGOSETPRINTER_BAMBU") }
func startProgram(exe string, args ...string) error { return exec.Command(exe, args...).Start() }
func showError(text string)                         { fmt.Fprintln(os.Stderr, text) }

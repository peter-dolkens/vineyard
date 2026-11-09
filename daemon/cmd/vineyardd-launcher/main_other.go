//go:build !windows

// Command vineyardd-launcher is Windows only; see main_windows.go.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "vineyardd-launcher is only used on Windows")
	os.Exit(1)
}

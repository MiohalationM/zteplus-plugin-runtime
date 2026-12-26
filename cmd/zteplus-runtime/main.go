package main

import (
	"os"
	"zteplus-plugin-runtime/applet"
)

func main() {
	os.Exit(applet.RunCLI(os.Args))
}

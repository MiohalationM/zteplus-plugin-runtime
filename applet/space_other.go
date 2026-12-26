//go:build !linux && !darwin

package applet

func checkSpace(string, int) error { return nil }

//go:build !desktop_offscreen

package main

import (
	"wanctl/plugins/remote-desktop/capture"
	"wanctl/plugins/remote-desktop/input"
)

func platformBackend() backend { return backend{capture.Preflight, capture.Native, input.Arm} }

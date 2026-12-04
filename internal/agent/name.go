package agent

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"unicode"
)

// defaultDeviceName supplies a human-readable label when --name is absent.
func defaultDeviceName() string {
	switch runtime.GOOS {
	case "android":
		if name := androidDeviceName(getprop); name != "" {
			return name
		}
	case "darwin":
		if name := darwinDeviceName(scutilLocalHostName); name != "" {
			return name
		}
	}
	host, _ := os.Hostname()
	return host
}

// darwinDeviceName prefers the stable macOS LocalHostName over the DHCP-mutable kernel hostname.
func darwinDeviceName(localHostName func() string) string {
	name := strings.TrimSpace(localHostName())
	if name == "" || len(name) > 255 || strings.Contains(name, "/") {
		return ""
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return ""
		}
	}
	return name
}

// Absolute paths prevent PATH hijacking (e.g. Termux's unexecutable getprop).
const (
	scutilPath  = "/usr/sbin/scutil"
	getpropPath = "/system/bin/getprop"
)

func scutilLocalHostName() string {
	out, err := exec.Command(scutilPath, "--get", "LocalHostName").Output()
	if err != nil {
		return ""
	}
	return string(out)
}

func androidDeviceName(prop func(string) string) string {
	for _, key := range []string{"ro.product.marketname", "ro.product.vendor.marketname", "ro.product.model", "ro.product.device"} {
		if name := sanitizeDeviceName(prop(key)); name != "" {
			return name
		}
	}
	return ""
}

func getprop(key string) string {
	out, err := exec.Command(getpropPath, key).Output()
	if err != nil {
		return ""
	}
	return string(out)
}

func sanitizeDeviceName(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
		case r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-._")
}

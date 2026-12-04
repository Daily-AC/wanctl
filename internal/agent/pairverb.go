package agent

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"strconv"
	"strings"
	"time"

	"wanctl/internal/adb"
	"wanctl/internal/transport"
)

const pairTimeout = 30 * time.Second

// runADBPair handles `adb-pair <port> <code>` on Android loopback without
// requiring elevation (bootstraps the adb elevation channel).
func (a *Agent) runADBPair(command string, out io.Writer) (handled bool, code int, err error) {
	fields := strings.Fields(command)
	if len(fields) == 0 || fields[0] != "adb-pair" {
		return false, 0, nil
	}
	if runtime.GOOS != "android" {
		return true, 0, fmt.Errorf("adb-pair is only meaningful on Android")
	}
	if len(fields) != 3 {
		return true, 0, fmt.Errorf(
			"usage: adb-pair <pairing-port> <6-digit-code>\n" +
				"Both are shown on the device under 设置 → 开发者选项 → 无线调试 → " +
				"使用配对码配对设备. Use the port from THAT screen, not the one on the " +
				"wireless debugging screen — they are different listeners.")
	}
	port, perr := strconv.Atoi(fields[1])
	if perr != nil || port <= 0 || port > 65535 {
		return true, 0, fmt.Errorf("adb-pair: %q is not a valid port", fields[1])
	}
	pairCode := fields[2]
	if len(pairCode) != 6 || strings.TrimFunc(pairCode, isDigit) != "" {
		return true, 0, fmt.Errorf("adb-pair: the pairing code is six digits; got %q", pairCode)
	}

	dir, derr := transport.ConfigDir()
	if derr != nil {
		return true, 0, derr
	}
	key, kerr := adb.LoadOrCreateKey(dir, adbKeyName(a.opts.Name))
	if kerr != nil {
		return true, 0, kerr
	}

	ctx, cancel := context.WithTimeout(context.Background(), pairTimeout)
	defer cancel()
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	if perr := adb.Pair(ctx, addr, key, pairCode); perr != nil {
		return true, 0, perr
	}
	fmt.Fprintf(out, "paired with adbd on port %d; wanctl's key is now in this device's adb_keys.\n", port)
	fmt.Fprintf(out, "The adb elevation channel becomes available once wireless debugging is on.\n")
	a.kickADBLink()
	return true, 0, nil
}

func isDigit(r rune) bool { return r >= '0' && r <= '9' }

// adbKeyName is what the device records alongside the key.
func adbKeyName(device string) string {
	if device == "" {
		return "wanctl-agent"
	}
	return "wanctl@" + device
}

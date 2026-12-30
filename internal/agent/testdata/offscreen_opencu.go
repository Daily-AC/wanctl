// Used only by TestL3DesktopDisplay's Go build overlay. Replace the
// platform launcher, leaving agent dispatch, policy and service intact.
package agent

import (
	"context"
	"fmt"

	"wanctl/internal/desktop"
	"wanctl/internal/protocol"
)

func (a *Agent) configureAndroidOpenCU(_ string, _ func(string) string) {
	a.openCUStart = func(context.Context) (desktop.OpenCUConnection, error) { return blockedOpenCU{}, nil }
}

type blockedOpenCU struct{}

func (blockedOpenCU) Do(ctx context.Context, _ protocol.DesktopRequest) (protocol.OpenCUResult, error) {
	fmt.Println("E2E OpenCU entered")
	<-ctx.Done()
	fmt.Println("E2E OpenCU cancelled")
	return protocol.OpenCUResult{}, ctx.Err()
}
func (blockedOpenCU) Close() {}

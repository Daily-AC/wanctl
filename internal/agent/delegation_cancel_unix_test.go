//go:build !windows

package agent

import (
	"io"
	"syscall"
	"testing"
	"time"
	"wanctl/internal/client"
	"wanctl/internal/policy"
)

func TestDelegatedActiveCommandsStopOnRevokeAndExpiry(t *testing.T) {
	type tc struct {
		name                string
		controllerTransport string
		revoke              bool
		prep                preparedDelegation
	}
	var cases []tc
	for _, agentTransport := range []string{"ws", "http"} {
		for _, controllerTransport := range []string{"ws", "http"} {
			for _, revoke := range []bool{false, true} {
				name := agentTransport + "-" + controllerTransport + "-" + map[bool]string{false: "expiry", true: "revoke"}[revoke]
				cases = append(cases, tc{
					name:                name,
					controllerTransport: controllerTransport,
					revoke:              revoke,
					prep:                prepareDelegationAgent(t, agentTransport, policy.ModeBypass, true),
				})
			}
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ttl := 1200 * time.Millisecond
			if tc.revoke {
				ttl = time.Minute
			}
			f := tc.prep.start(t, tc.controllerTransport, ttl)
			command, pidFile := remoteProbe(t)
			done := make(chan error, 1)
			go func() {
				_, err := f.c.ExecTo(f.ctx, client.ExecRequest{Target: f.target, Command: command, OneShot: true}, io.Discard, io.Discard)
				done <- err
			}()
			pid := waitForRemotePID(t, pidFile)
			t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
			if tc.revoke {
				f.tokens.revoke()
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("revoked/expired command reported success")
				}
			case <-time.After(6 * time.Second):
				t.Fatal("command still connected")
			}
			if !remoteGone(pid, 3*time.Second) {
				t.Fatal("revoked/expired command process survived")
			}
		})
	}
}

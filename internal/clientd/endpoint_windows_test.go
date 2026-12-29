package clientd

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"wanctl/internal/localuser"
)

func TestWindowsPipeIdentityAndExclusiveInstance(t *testing.T) {
	if !localuser.Ordinary() {
		t.Skip("requires ordinary interactive user")
	}
	id, err := localuser.TokenIdentity(windows.GetCurrentProcessToken())
	if err != nil {
		t.Fatal(err)
	}
	ep := endpoint{config: t.TempDir(), scope: fmt.Sprintf("%x", rand.Text())}
	if err := ep.locate(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ep.address, `\\.\pipe\wanctl-client-`+id.Logon+"-") {
		t.Fatal("pipe outside local logon")
	}
	root, err := localuser.PrivateDir(ep.dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	secret, err := newSecret(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	l, err := ep.listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if other, err := ep.listen(ctx); err == nil {
		other.Close()
		t.Fatal("second first-instance succeeded")
	}
	sd, err := windows.GetSecurityInfo(l.(*pipeListener).next, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount != 1 {
		t.Fatal("unexpected pipe DACL")
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if windows.GetAce(acl, 0, &ace) != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE ||
		(*windows.SID)(unsafe.Pointer(&ace.SidStart)).String() != id.SID {
		t.Fatal("non-user pipe ACE")
	}
	for range 2 {
		c, err := ep.dial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		peer, err := l.accept(ctx)
		if err != nil {
			t.Fatal(err)
		}
		deadline, _ := ctx.Deadline()
		if c.SetDeadline(deadline) != nil || peer.SetDeadline(deadline) != nil {
			t.Fatal("pipe deadlines unavailable")
		}
		done := make(chan error, 1)
		go func() { done <- serverHello(peer, ep.scope, secret) }()
		if err := clientHello(c, ep.scope, ep.secret); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		c.Close()
		peer.Close()
	}
}

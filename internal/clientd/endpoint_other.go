//go:build !linux && !darwin && !windows

package clientd

import (
	"context"
	"os/exec"
)

func (*endpoint) locate() error                           { return ErrUnavailable }
func (endpoint) dial(context.Context) (connection, error) { return nil, ErrUnavailable }
func (endpoint) listen(context.Context) (listener, error) { return nil, ErrUnavailable }

func detach(*exec.Cmd) {}

//go:build !linux && !darwin && !windows

package clientd

import (
	"context"
	"os"
	"os/exec"
)

func (*endpoint) locate() error                           { return ErrUnavailable }
func (endpoint) dial(context.Context) (connection, error) { return nil, ErrUnavailable }
func (endpoint) listen(context.Context) (listener, error) { return nil, ErrUnavailable }
func tryLock(*os.File) error                              { return ErrUnavailable }
func detach(*exec.Cmd)                                    {}

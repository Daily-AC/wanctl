//go:build !windows && !darwin && !linux

package main

func ordinaryUser() bool { return false }

//go:build !linux && !darwin

package main

func unlimitedLineInput() func() { return func() {} }

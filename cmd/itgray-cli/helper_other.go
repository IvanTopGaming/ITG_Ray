//go:build !windows

package main

import "errors"

func helperOwnerSID(uint32) (string, error) { return "", errors.New("Windows-only") }

//go:build !windows

package main

import (
	"context"
	"errors"

	"github.com/itg-team/itg-ray/internal/chainctl"
)

func runHelper(context.Context, []byte, []byte, string, chainctl.SessionOptions) error {
	return errors.New("--use-helper is Windows-only")
}

//go:build windows

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"

	"github.com/itg-team/itg-ray/internal/helper/wintun"
	"github.com/itg-team/itg-ray/internal/logging"
)

// TunCreateArgs is the JSON payload of OpTunCreate.
type TunCreateArgs struct {
	Name string `json:"name"`
}

// TunCreateResult is the JSON payload returned by OpTunCreate.
type TunCreateResult struct {
	LUID uint64 `json:"luid"`
}

// TunDestroyArgs is the JSON payload of OpTunDestroy.
type TunDestroyArgs struct {
	Name string `json:"name"`
}

var (
	tunMu       sync.Mutex
	tunAdapters = map[string]*wintun.Adapter{}
)

func ensureTunAdapter(name string) (*wintun.Adapter, error) {
	tunMu.Lock()
	defer tunMu.Unlock()
	if _, ok := tunAdapters[name]; ok {
		return nil, fmt.Errorf("TUN adapter %q is already reserved", name)
	}
	ad, err := wintun.Create(name)
	if err != nil {
		return nil, err
	}
	tunAdapters[name] = ad
	return ad, nil
}

func closeTunAdapter(name string) error {
	tunMu.Lock()
	defer tunMu.Unlock()
	ad, ok := tunAdapters[name]
	if !ok {
		return nil
	}
	if err := ad.Close(); err != nil {
		return err
	}
	delete(tunAdapters, name)
	return nil
}

// NewTunCreateHandler creates a WinTUN adapter and stores it under its name.
func NewTunCreateHandler() Handler {
	return func(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
		var a TunCreateArgs
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, fmt.Errorf("decode args: %w", err)
		}
		if a.Name == "" {
			return nil, fmt.Errorf("name is required")
		}
		slog.Info("tun create", slog.String("scope", "helper"), slog.String("name", a.Name))
		chainMu.Lock()
		defer chainMu.Unlock()
		if activeSess != nil && activeSess.tunName == a.Name {
			return nil, fmt.Errorf("adapter is owned by an active session")
		}
		ad, err := ensureTunAdapter(a.Name)
		if err != nil {
			slog.Error("tun create failed", slog.String("scope", "helper"),
				slog.String("name", a.Name), slog.String("err", logging.RedactError(err)))
			return nil, err
		}
		return json.Marshal(TunCreateResult{LUID: ad.LUID()})
	}
}

// NewTunDestroyHandler removes a previously-created adapter.
func NewTunDestroyHandler() Handler {
	return func(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
		var a TunDestroyArgs
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, fmt.Errorf("decode args: %w", err)
		}
		slog.Info("tun destroy", slog.String("scope", "helper"), slog.String("name", a.Name))
		chainMu.Lock()
		defer chainMu.Unlock()
		if activeSess != nil && activeSess.tunName == a.Name {
			return nil, fmt.Errorf("adapter is owned by an active session")
		}
		if err := closeTunAdapter(a.Name); err != nil {
			slog.Error("tun destroy failed", slog.String("scope", "helper"),
				slog.String("name", a.Name), slog.String("err", logging.RedactError(err)))
			return nil, err
		}
		return json.RawMessage(`{}`), nil
	}
}

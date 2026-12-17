//go:build windows

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/itg-team/itg-ray/internal/helper/route"
	"github.com/itg-team/itg-ray/internal/logging"
)

// RouteSnapshotResult is what OpRouteSnapshot returns.
type RouteSnapshotResult struct {
	Routes []route.Entry `json:"routes"`
}

// NewRouteSnapshotHandler reads the current route table.
func NewRouteSnapshotHandler() Handler {
	return func(_ context.Context, _ json.RawMessage) (json.RawMessage, error) {
		slog.Info("route snapshot", slog.String("scope", "helper"))
		entries, err := route.Snapshot()
		if err != nil {
			slog.Error("route snapshot failed", slog.String("scope", "helper"),
				slog.String("err", logging.RedactError(err)))
			return nil, err
		}
		slog.Debug("route snapshot ok", slog.String("scope", "helper"), slog.Int("count", len(entries)))
		return json.Marshal(RouteSnapshotResult{Routes: entries})
	}
}

// NewRouteAddHandler installs one route entry.
func NewRouteAddHandler() Handler {
	return func(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
		var e route.Entry
		if err := json.Unmarshal(args, &e); err != nil {
			return nil, fmt.Errorf("decode args: %w", err)
		}
		slog.Info("route add", slog.String("scope", "helper"), slog.String("dest", e.DestCIDR))
		if err := route.Add(e); err != nil {
			slog.Error("route add failed", slog.String("scope", "helper"),
				slog.String("dest", e.DestCIDR), slog.String("err", logging.RedactError(err)))
			return nil, err
		}
		slog.Debug("route add ok", slog.String("scope", "helper"), slog.String("dest", e.DestCIDR))
		return json.RawMessage(`{}`), nil
	}
}

// NewRouteRemoveHandler removes one route entry.
func NewRouteRemoveHandler() Handler {
	return func(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
		var e route.Entry
		if err := json.Unmarshal(args, &e); err != nil {
			return nil, fmt.Errorf("decode args: %w", err)
		}
		slog.Info("route remove", slog.String("scope", "helper"), slog.String("dest", e.DestCIDR))
		if err := route.Remove(e); err != nil {
			slog.Error("route remove failed", slog.String("scope", "helper"),
				slog.String("dest", e.DestCIDR), slog.String("err", logging.RedactError(err)))
			return nil, err
		}
		slog.Debug("route remove ok", slog.String("scope", "helper"), slog.String("dest", e.DestCIDR))
		return json.RawMessage(`{}`), nil
	}
}

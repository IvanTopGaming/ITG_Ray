package main

import (
	"log/slog"

	"github.com/itg-team/itg-ray/internal/clashapi"
	"github.com/itg-team/itg-ray/internal/configgen"
	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/logging"
)

func newRoutingClient(dataDir string) (*clashapi.Client, error) {
	secret, err := clashapi.LoadOrCreateSecret(dataDir)
	if err != nil {
		return nil, err
	}
	return clashapi.New(configgen.ClashAPIPort, secret), nil
}

func watchRouting(h *hub.Hub, publish func(string) error) {
	events := h.Subscribe(64)
	go func() {
		for e := range events {
			onRoutingEvent(e, publish)
		}
	}()
}

func onRoutingEvent(e hub.Event, publish func(string) error) {
	if e.Name != hub.EventVPNStatus || e.Payload["status"] != string(hub.StatusConnected) {
		return
	}
	id, _ := e.Payload["sessionId"].(string)
	if err := publish(id); err != nil {
		slog.Warn("routing mode read failed", slog.String("scope", "run"), slog.String("err", logging.RedactError(err)))
	}
}

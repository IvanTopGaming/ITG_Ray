package chainctl

import (
	"context"
	"log/slog"
	"time"

	"github.com/itg-team/itg-ray/internal/hub"
)

// runPoller is the 1-Hz goroutine spawned after a successful bringUp (or
// after Reconcile detects an already-running helper). It publishes
// vpn:speed every tick from the byte-counter delta and emits chain:error
// + transitions status to "error" if the helper reports the chain has
// stopped running between ticks (crash detection).
func (c *Controller) runPoller(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			pollCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			state, err := c.d.Helper.ServiceStatus(pollCtx)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				c.mu.Lock()
				if ctx.Err() != nil || c.cancel == nil {
					c.mu.Unlock()
					return
				}
				c.session.Unavailable = true
				c.mu.Unlock()
				slog.Warn("chainctl poll error",
					slog.String("scope", "chainctl"), slog.String("err", err.Error()))
				failures++
				if failures < 3 {
					continue
				}
				state = ChainState{LastError: "helper status unavailable", CleanupPending: true}
			} else {
				failures = 0
			}
			if !state.Running {
				blocking := state.GuardActive || state.CleanupPending
				if !blocking {
					ks, kerr := c.d.KillSwitch()
					if kerr != nil {
						slog.Error("chainctl: kill-switch load failed, failing closed",
							slog.String("scope", "chainctl.poll"), slog.Any("err", kerr))
					}
					blocking = kerr != nil || ks.Enabled
				}

				c.mu.Lock()
				if ctx.Err() != nil || c.cancel == nil {
					c.mu.Unlock()
					return
				}
				mode := c.mode
				blocking = blocking || c.guardActive
				if err == nil {
					c.guardActive = state.GuardActive
					c.session.Unavailable = false
					c.session.LastConfirmedAt = time.Now().UnixMilli()
				}
				c.d.Hub.Publish(hub.Event{Name: hub.EventChainError, Payload: map[string]any{"kind": "chain_crashed", "message": state.LastError}})
				if blocking {
					c.cancel()
					c.cancel = nil
					c.cleanupPending = true
					c.cleanupMode = mode
					c.d.Hub.Publish(hub.Event{Name: hub.EventVPNStatus, Payload: map[string]any{"status": string(hub.StatusError), "guardActive": c.guardActive, "statusUnavailable": c.session.Unavailable, "cleanupPending": true, "sessionId": c.session.ID, "lastConfirmedAt": c.session.LastConfirmedAt}})
				} else {
					c.disconnecting = true
					c.d.Hub.Publish(hub.Event{Name: hub.EventVPNStatus, Payload: map[string]any{"status": string(hub.StatusDisconnecting)}})
				}
				c.current = nil
				// Note: unlike Stop(), we deliberately do NOT clearSession here —
				// an unsolicited drop is not a user disconnect, so the session is
				// preserved for next-boot Reconcile.
				c.mu.Unlock()

				if !blocking {
					cleanup, cancel := context.WithTimeout(ctx, 10*time.Second)
					err := c.tearDown(cleanup, mode)
					cancel()
					c.mu.Lock()
					if ctx.Err() != nil || c.cancel == nil {
						c.mu.Unlock()
						return
					}
					status := hub.StatusIdle
					c.disconnecting = false
					if err != nil {
						c.cleanupPending = true
						c.cleanupMode = mode
						status = hub.StatusError
					} else {
						c.session = SessionInfo{}
					}
					if c.cancel != nil {
						c.cancel()
						c.cancel = nil
					}
					c.d.Hub.Publish(hub.Event{
						Name:    hub.EventVPNStatus,
						Payload: map[string]any{"status": string(status)},
					})
					c.mu.Unlock()
				}
				return
			}
			c.mu.Lock()
			if ctx.Err() != nil || c.cancel == nil {
				c.mu.Unlock()
				return
			}
			c.session.Unavailable = false
			if state.SessionID != "" {
				if c.guardActive && !state.GuardActive {
					c.d.Hub.Publish(hub.Event{Name: hub.EventChainError, Payload: map[string]any{
						"kind": "guard_unconfirmed", "sessionId": c.session.ID, "message": "Network protection could not be verified",
					}})
				}
				c.guardActive = state.GuardActive
			}
			c.session.LastConfirmedAt = time.Now().UnixMilli()
			if state.DownBytes > c.prevDown {
				c.session.LastProxyDownlinkAt = c.session.LastConfirmedAt
			}
			elapsed := now.Sub(c.prevAt).Seconds()
			var up, down uint64
			if elapsed > 0 && c.prevAt.Year() > 1 {
				if state.UpBytes >= c.prevUp {
					up = uint64(float64(state.UpBytes-c.prevUp) / elapsed)
				}
				if state.DownBytes >= c.prevDown {
					down = uint64(float64(state.DownBytes-c.prevDown) / elapsed)
				}
			}
			c.prevAt = now
			c.prevUp = state.UpBytes
			c.prevDown = state.DownBytes
			c.d.Hub.Publish(hub.Event{
				Name:    hub.EventVPNSpeed,
				Payload: map[string]any{"upBps": up, "downBps": down},
			})
			c.mu.Unlock()
		}
	}
}

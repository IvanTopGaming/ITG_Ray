package server

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/helper/dns"
	"github.com/itg-team/itg-ray/internal/helper/supervisor"
	"github.com/itg-team/itg-ray/internal/helper/undo"
	"github.com/stretchr/testify/require"
	"inet.af/wf"
)

type failedCloseStats struct{ calls int }

func TestGuardRetriesTemporaryProbeRuleRemoval(t *testing.T) {
	calls := 0
	g := windowsGuard{deleteRule: func(wf.RuleID) error {
		calls++
		if calls == 1 {
			return errors.New("temporary WFP error")
		}
		return nil
	}}
	require.Error(t, g.removeProbe(wf.RuleID{}))
	require.NoError(t, g.retryProbes())
	require.NoError(t, g.retryProbes())
	require.Equal(t, 2, calls)
}

func (f *failedCloseStats) Counters(context.Context) (uint64, uint64, error) { return 0, 0, nil }
func (f *failedCloseStats) Close() error                                     { f.calls++; return errors.New("already closed") }

func TestGuardStatusChecksLiveSessionUntilRelease(t *testing.T) {
	var checkErr error
	checks := 0
	guard := &windowsGuard{
		active: true,
		verifyActive: func() error {
			checks++
			return checkErr
		},
		release: func() error { return nil },
	}
	withActiveSess(t, &chainState{sessionID: "owned", guard: guard, stopping: true})
	status := NewServiceStatusHandler("test", time.Now())
	for _, err := range []error{nil, errors.New("lost WFP session"), nil} {
		checkErr = err
		raw, statusErr := status(t.Context(), nil)
		require.NoError(t, statusErr)
		var res ServiceStatusResult
		require.NoError(t, json.Unmarshal(raw, &res))
		require.Equal(t, err == nil, res.GuardActive)
		require.True(t, res.CleanupPending)
	}
	require.NoError(t, guard.Close())
	raw, err := status(t.Context(), nil)
	require.NoError(t, err)
	require.NotContains(t, string(raw), `"guard_active":true`)
	require.Equal(t, 3, checks)
}

func TestGuardReleaseWaitsForConfirmedRemoval(t *testing.T) {
	var closes, checks int
	guard := &windowsGuard{
		active:  true,
		release: sync.OnceValue(func() error { closes++; return errors.New("lost close reply") }),
		verifyRemoval: func() error {
			checks++
			if checks < 3 {
				return errors.New("filter remains")
			}
			return nil
		},
	}
	withActiveSess(t, &chainState{sessionID: "owned", guard: guard})
	chainMu.Lock()
	errs := stopChainLocked(true)
	chainMu.Unlock()
	require.Empty(t, errs)
	require.True(t, guard.active)
	require.Zero(t, closes)
	for range 2 {
		require.ErrorContains(t, StopActiveChain(), "filter remains")
		require.True(t, IsCleanupPending())
		require.False(t, guard.active)
	}
	require.NoError(t, StopActiveChain())
	require.False(t, IsCleanupPending())
	require.Equal(t, 1, closes)
	require.Equal(t, 3, checks)
}

func TestStopPartialFailurePreservesOnlyPendingWindowsResources(t *testing.T) {
	originalStop, originalDNS, originalNRPT := stopChainCores, restoreChainDNS, removeChainNRPT
	originalSave, originalUndo := saveChainUndo, clearChainUndo
	t.Cleanup(func() {
		stopChainCores, restoreChainDNS, removeChainNRPT = originalStop, originalDNS, originalNRPT
		saveChainUndo, clearChainUndo = originalSave, originalUndo
	})
	stopCalls, dnsCalls, nrptCalls, saveCalls, undoCalls := 0, 0, 0, 0, 0
	stopChainCores = func(_ time.Duration, xray, singbox coreStopper) (error, error) {
		stopCalls++
		if stopCalls == 1 {
			return nil, errors.New("core still alive")
		}
		require.Nil(t, xray)
		require.NotNil(t, singbox)
		return nil, nil
	}
	restoreChainDNS = func(dns.Settings) error {
		dnsCalls++
		if dnsCalls == 1 {
			return errors.New("dns unavailable")
		}
		return nil
	}
	removeChainNRPT = func(string) error { nrptCalls++; return nil }
	saveChainUndo = func(_ string, j undo.Journal) error {
		saveCalls++
		require.Empty(t, j.Routes)
		require.Empty(t, j.NRPTName)
		require.Len(t, j.DNSPrior, 1)
		return nil
	}
	clearChainUndo = func(string) error { undoCalls++; return nil }
	stats := &failedCloseStats{}
	sess := &chainState{sessionID: "owned", xray: &supervisor.Child{}, singbox: &supervisor.Child{}, xrayAPI: stats, dnsPrior: &dns.Settings{}, nrptName: "owned", journaled: true}
	withActiveSess(t, sess)
	handler := NewStopChainHandler()
	raw, err := handler(context.Background(), json.RawMessage(`{"session_id":"owned"}`))
	require.NoError(t, err)
	require.Contains(t, string(raw), "partial_errors")
	require.False(t, IsChainActive())
	require.Zero(t, undoCalls, "failed cleanup must preserve recovery journal")
	chainMu.Lock()
	retained := activeSess == sess
	chainMu.Unlock()
	require.True(t, retained)
	_, _, running := readChainCounters(context.Background())
	require.False(t, running)
	_, err = NewStartChainHandler()(context.Background(), json.RawMessage(`{"server_host":"192.0.2.1","server_port":443,"mode":"sysproxy"}`))
	require.Error(t, err)
	raw, err = handler(context.Background(), json.RawMessage(`{"session_id":"owned"}`))
	require.NoError(t, err)
	require.NotContains(t, string(raw), "partial_errors")
	require.Equal(t, 2, stopCalls)
	require.Equal(t, 2, dnsCalls)
	require.Equal(t, 1, nrptCalls)
	require.Equal(t, 1, saveCalls)
	require.Equal(t, 1, undoCalls)
	require.Equal(t, 1, stats.calls)
	chainMu.Lock()
	cleared := activeSess == nil
	chainMu.Unlock()
	require.True(t, cleared)
}

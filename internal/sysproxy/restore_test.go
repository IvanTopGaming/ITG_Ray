package sysproxy

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type memoryProxy struct {
	values  map[string]proxyValue
	journal *proxyJournal
	fail    string
}

func (s *memoryProxy) read(k string) (proxyValue, error) {
	return s.values[k], nil
}

func (s *memoryProxy) write(k string, v proxyValue) error {
	if s.journal == nil || s.journal.Pending == 0 {
		return errors.New("write without journal")
	}
	if s.fail == k {
		return errors.New("write failed")
	}
	if v.Type == 0 {
		delete(s.values, k)
	} else {
		s.values[k] = v
	}
	return nil
}

func (s *memoryProxy) save(j *proxyJournal) error {
	s.journal = nil
	if j != nil {
		cp := *j
		s.journal = &cp
	}
	return nil
}

var targetProxy = [3]proxyValue{{Type: 1, Text: "socks=127.0.0.1:1080"}, {Type: 1, Text: "<local>"}, {Type: 4, Number: 1}}

func TestRestorePreservesAbsentAndPreviouslyEnabledProxy(t *testing.T) {
	for _, before := range []map[string]proxyValue{
		{},
		{"ProxyServer": {Type: 2, Text: "%PROXY%"}, "ProxyOverride": {Type: 1, Text: "*.example"}, "ProxyEnable": {Type: 4, Number: 1}},
		{"ProxyServer": {Type: 1, Text: ""}, "ProxyEnable": {Type: 4}},
	} {
		s := &memoryProxy{values: map[string]proxyValue{}}
		for k, v := range before {
			s.values[k] = v
		}
		require.NoError(t, applyProxy(s, targetProxy))
		require.Equal(t, 3, s.journal.Pending)
		require.NoError(t, restoreProxy(s, s.journal))
		require.Nil(t, s.journal)
		require.Equal(t, before, s.values)
		require.NoError(t, restoreProxy(s, s.journal))
	}
}

func TestProxyRestoreSkipsExternalChangeAndRetriesUnfinishedWrite(t *testing.T) {
	s := &memoryProxy{values: map[string]proxyValue{}}
	require.NoError(t, applyProxy(s, targetProxy))
	changed := proxyValue{Type: 1, Text: "corp.example:8080"}
	s.values["ProxyServer"] = changed
	s.fail = "ProxyOverride"
	require.Error(t, restoreProxy(s, s.journal))
	require.Equal(t, 2, s.journal.Pending)
	require.Equal(t, targetProxy[2], s.values["ProxyEnable"])
	s.fail = ""
	require.NoError(t, restoreProxy(s, s.journal))
	require.Equal(t, map[string]proxyValue{"ProxyServer": changed, "ProxyEnable": targetProxy[2]}, s.values)
	require.Nil(t, s.journal)
}

func TestProxyPartialApplyRollsBack(t *testing.T) {
	for _, name := range proxyNames {
		s := &memoryProxy{values: map[string]proxyValue{}, fail: name}
		require.ErrorContains(t, applyProxy(s, targetProxy), name)
		require.Empty(t, s.values)
		require.Nil(t, s.journal)
	}
}

func TestProxyVerificationAfterInterruptedSetup(t *testing.T) {
	s := &memoryProxy{values: map[string]proxyValue{}}
	require.Error(t, verifyProxy(s, nil))
	j := &proxyJournal{Applied: targetProxy}
	for i, name := range proxyNames {
		j.Pending = i + 1
		require.Error(t, verifyProxy(s, j))
		s.values[name] = targetProxy[i]
	}
	require.NoError(t, verifyProxy(s, j))
	s.values["ProxyEnable"] = proxyValue{Type: 4}
	require.ErrorContains(t, verifyProxy(s, j), "changed externally")
	require.Zero(t, s.values["ProxyEnable"].Number)
}

func TestProxyReconnectPreservesOriginalJournal(t *testing.T) {
	previous := proxyValue{Type: 1, Text: "corp.example:8080"}
	s := &memoryProxy{values: map[string]proxyValue{"ProxyServer": previous}}
	require.NoError(t, setOrResumeProxy(s, nil, targetProxy))
	before := *s.journal
	s.fail = "ProxyServer"
	require.NoError(t, setOrResumeProxy(s, s.journal, targetProxy))
	changed := targetProxy
	changed[0].Text = "socks=127.0.0.1:8081"
	require.ErrorContains(t, setOrResumeProxy(s, s.journal, changed), "disconnect")
	require.Equal(t, before, *s.journal)
	require.Equal(t, targetProxy[0], s.values["ProxyServer"])
	s.values["ProxyOverride"] = proxyValue{Type: 1, Text: "*.example"}
	require.ErrorContains(t, setOrResumeProxy(s, s.journal, targetProxy), "changed externally")
	require.Equal(t, before, *s.journal)
	s.fail = ""
	require.NoError(t, restoreProxy(s, s.journal))
	require.Equal(t, previous, s.values["ProxyServer"])
	require.Equal(t, "*.example", s.values["ProxyOverride"].Text)
	require.NotContains(t, s.values, "ProxyEnable")
}

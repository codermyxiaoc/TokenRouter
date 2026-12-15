package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIProxyStreamCircuitThresholdTTLAndSuccessReset(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	circuit := newOpenAIProxyStreamCircuit(openAIProxyStreamCircuitSettings{
		failureThreshold: 2,
		failureWindow:    time.Minute,
		quarantineTTL:    10 * time.Minute,
		maxEntries:       16,
	})

	tripped, _ := circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base)
	require.False(t, tripped)
	require.False(t, circuit.isBlocked(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base))
	require.True(t, circuit.recordSuccess(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}))

	tripped, _ = circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base.Add(10*time.Second))
	require.False(t, tripped, "success must clear the previous failure observation")
	tripped, until := circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base.Add(20*time.Second))
	require.True(t, tripped)
	require.Equal(t, base.Add(20*time.Second+10*time.Minute), until)
	require.True(t, circuit.isBlocked(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, until.Add(-time.Nanosecond)))
	require.False(t, circuit.isBlocked(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, until), "TTL expiry must re-admit the proxy")

	tripped, _ = circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 2}, base)
	require.False(t, tripped)
	tripped, _ = circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 2}, base.Add(2*time.Minute))
	require.False(t, tripped, "failures outside the window must not accumulate")
}

// 同一复用连接引发的并发断流只应累计一次，独立的后续故障仍可触发隔离。
func TestOpenAIProxyStreamCircuitCollapsesBurstFailures(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	circuit := newOpenAIProxyStreamCircuit(openAIProxyStreamCircuitSettings{
		failureThreshold: 2,
		failureWindow:    time.Minute,
		quarantineTTL:    10 * time.Minute,
		collapseInterval: 3 * time.Second,
		maxEntries:       16,
	})

	tripped, _ := circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base)
	require.False(t, tripped)
	tripped, _ = circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base.Add(time.Second))
	require.False(t, tripped, "折叠窗口内的并发断流不能重复累计")
	tripped, _ = circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base.Add(2*time.Second))
	require.False(t, tripped, "折叠窗口内的并发断流不能重复累计")
	require.False(t, circuit.isBlocked(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base.Add(2*time.Second)))

	tripped, _ = circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base.Add(5*time.Second))
	require.True(t, tripped, "折叠窗口后的独立故障应触发隔离")
	require.True(t, circuit.isBlocked(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base.Add(5*time.Second)))
}

// 显式禁用后不记录故障，也不产生任何隔离容量。
func TestOpenAIProxyStreamCircuitDisabled(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	circuit := newOpenAIProxyStreamCircuit(openAIProxyStreamCircuitSettings{
		disabled:         true,
		failureThreshold: 1,
		failureWindow:    time.Minute,
		quarantineTTL:    10 * time.Minute,
		maxEntries:       16,
	})

	tripped, _ := circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base)
	require.False(t, tripped)
	require.False(t, circuit.isBlocked(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base))
	require.Equal(t, 0, circuit.activeBlockCount(base))
}

func TestOpenAIProxyStreamCircuitActiveBlockCount(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	circuit := newOpenAIProxyStreamCircuit(openAIProxyStreamCircuitSettings{
		failureThreshold: 1,
		failureWindow:    time.Minute,
		quarantineTTL:    10 * time.Minute,
		maxEntries:       16,
	})

	require.Equal(t, 0, circuit.activeBlockCount(base))
	tripped, until := circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base)
	require.True(t, tripped)
	circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 2}, base)
	require.Equal(t, 2, circuit.activeBlockCount(base.Add(time.Second)))
	require.Equal(t, 0, circuit.activeBlockCount(until), "到期隔离不应计入活跃数量")
}

// 第二次调度的 context 只绕过代理隔离，不会清除熔断状态。
func TestOpenAIProxyStreamQuarantineBypassContext(t *testing.T) {
	proxyID := int64(7)
	account := &Account{ID: 1, Platform: PlatformOpenAI, ProxyID: &proxyID}
	svc := &OpenAIGatewayService{}
	svc.openaiProxyStreamCircuit = newOpenAIProxyStreamCircuit(openAIProxyStreamCircuitSettings{
		failureThreshold: 1,
		failureWindow:    time.Minute,
		quarantineTTL:    10 * time.Minute,
		maxEntries:       16,
	})
	svc.openaiProxyStreamCircuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: proxyID}, time.Now())

	ctx := context.Background()
	require.True(t, svc.isOpenAIProxyStreamQuarantined(ctx, account))
	require.False(t, svc.isOpenAIProxyStreamQuarantined(withOpenAIProxyStreamQuarantineBypass(ctx), account))
}

func TestOpenAIProxyStreamCircuitBoundsEntries(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	circuit := newOpenAIProxyStreamCircuit(openAIProxyStreamCircuitSettings{
		failureThreshold: 1,
		failureWindow:    time.Minute,
		quarantineTTL:    10 * time.Minute,
		maxEntries:       2,
	})

	circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}, base)
	circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 2}, base.Add(time.Second))
	circuit.recordFailure(openAIProxyStreamCircuitKey{accountID: 1, proxyID: 3}, base.Add(2*time.Second))

	circuit.mu.Lock()
	defer circuit.mu.Unlock()
	require.Len(t, circuit.entries, 2)
	_, oldestRetained := circuit.entries[openAIProxyStreamCircuitKey{accountID: 1, proxyID: 1}]
	require.False(t, oldestRetained, "the oldest entry must be evicted at the bound")
}

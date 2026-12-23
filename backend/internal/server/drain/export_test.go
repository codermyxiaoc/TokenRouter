package drain

// ResetForTest 重置停机状态，隔离单测。
func ResetForTest() {
	draining.Store(false)
	webSocketSessions.Store(0)
}

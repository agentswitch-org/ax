package state

func SwapRuntimeObserverForTest(fn RuntimeObserver) func() {
	runtimeObserverMu.Lock()
	prev := runtimeObserver
	runtimeObserver = fn
	runtimeObserverMu.Unlock()
	return func() {
		runtimeObserverMu.Lock()
		runtimeObserver = prev
		runtimeObserverMu.Unlock()
	}
}

package relayagent

// RunOnceForTest runs a real connection without Run's automatic reconnect.
var RunOnceForTest = (*Agent).runOnce

package proxy

// CodexTraceSocket contains cumulative counters for the local TCP socket.
// When a proxy terminates TCP, the counters cover only the first hop.
type CodexTraceSocket struct {
	Scope              string `json:"scope"`
	BytesReceived      uint64 `json:"bytes_received"`
	BytesSent          uint64 `json:"bytes_sent"`
	BytesRetransmitted uint64 `json:"bytes_retransmitted"`
	RTTMillis          uint32 `json:"rtt_ms,omitempty"`
	TCPState           uint8  `json:"tcp_state"`
}
